import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import type { Editor } from '@tiptap/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { onLocalStoreSessionEnd } from '@/lib/local-store-db'
import { IssueCollaborationProvider, MAX_COLLABORATION_FRAME_BYTES } from '@/lib/issue-collaboration'
import { clearSessionCaches, flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import { viewer } from '@/test/fixtures'
import { IssueDescriptionEditor } from './issue-description-editor'
import * as recovery from './editor/document-recovery'
import { insertImageFiles } from './editor/image-extension'
import { serializeDescription } from './editor/editor-content'
import { descriptionRecoveryKey, readDescriptionRecovery } from './editor/description-recovery'

vi.mock('@/i18n/i18n', () => ({ useI18n: () => ({ t: (value: string) => value }) }))
vi.mock('@/lib/api', () => ({ realtimeClientId: () => 'editor-test' }))

class Socket {
  static OPEN = 1
  static instances: Socket[] = []
  readyState = 0
  sent: unknown[] = []
  onopen?: () => void
  onmessage?: (event: { data: unknown }) => void
  onclose?: () => void
  constructor() { Socket.instances.push(this) }
  send(value: unknown) { this.sent.push(value) }
  close() { if (this.readyState === 3) return; this.readyState = 3; this.onclose?.() }
  sync(documentId = 'document-1', contentState?: string, bodyDeltas = false) {
    this.readyState = 1
    this.onopen?.()
    this.onmessage?.({ data: JSON.stringify({ type: 'document.sync', documentId, contentState, updates: [], bodyDeltas }) })
  }
}

const collab = { workspaceKey: 'test', issueId: 'issue-1', documentId: 'document-1', documentVersion: 3, viewer }

describe('real Tiptap description collaboration', () => {
  beforeEach(() => {
    sessionStorage.clear()
    Socket.instances = []
    vi.stubGlobal('WebSocket', Socket)
    vi.stubGlobal('ResizeObserver', class { observe() {} disconnect() {} unobserve() {} })
    Range.prototype.getClientRects = () => [] as unknown as DOMRectList
    Range.prototype.getBoundingClientRect = () => new DOMRect()
  })
  afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

  it('saves the debounced description behind a running save before session end', async () => {
    let release!: () => void
    const persist = vi.fn().mockImplementationOnce(() => new Promise<void>(resolve => { release = resolve })).mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    vi.useFakeTimers()
    await act(async () => {
      editor!.commands.insertContent('First ')
      fireEvent.blur(screen.getByRole('textbox'))
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(persist).toHaveBeenCalledOnce()
    await act(async () => {
      editor!.commands.insertContent('Second ')
      const saving = flushBeforeSessionEnd()
      release()
      await saving
    })
    expect(persist).toHaveBeenCalledTimes(2)
    expect(persist.mock.calls[1][0].markdown).toContain('Second')
    expect(persist.mock.calls[1][2]).toBe(4)
  })

  it('reports a description edited after the initial logout flush', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    vi.useFakeTimers()
    await act(async () => {
      const saving = flushBeforeSessionEnd()
      editor!.commands.insertContent('Late edit ')
      expect(await saving).toBe(false)
      expect(persist).not.toHaveBeenCalled()
      expect(await flushBeforeSessionEnd()).toBe(true)
      expect(persist.mock.calls[0][0].markdown).toContain('Late edit')
    })
  })

  it('skips an idle document while its recovery store is opening', async () => {
    const flush = vi.spyOn(IssueCollaborationProvider.prototype, 'flushDocumentOutbox').mockReturnValue(new Promise(() => {}))
    try {
      const document = { ...collab, issueId: undefined, documentBody: vi.fn() }
      render(<IssueDescriptionEditor value="Original" collaboration={document}/>)
      await waitFor(() => expect(Socket.instances).toHaveLength(1))
      vi.useFakeTimers()
      const saving = flushBeforeSessionEnd(100)
      await vi.advanceTimersByTimeAsync(100)
      expect(await saving).toBe(true)
      expect(flush).not.toHaveBeenCalled()
    } finally { flush.mockRestore() }
  })

  it('keeps the size warning and local text until Undo lets the document save', async () => {
    const batches: Awaited<ReturnType<typeof recovery.sealDocumentRecovery>> = []
    const stage = vi.spyOn(recovery, 'stageDocumentRecovery').mockImplementation(async (scope, id, update) => { batches.push({ scope, id, update }) })
    const seal = vi.spyOn(recovery, 'sealDocumentRecovery').mockImplementation(async () => [...batches])
    const clear = vi.spyOn(recovery, 'clearDocumentRecovery').mockResolvedValue()
    try {
      let editor: Editor | null = null
      const document = { ...collab, issueId: undefined, documentBody: vi.fn() }
      render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={document}/>)
      await waitFor(() => expect(Socket.instances).toHaveLength(1))
      const socket = Socket.instances[0]
      const frames = () => socket.sent.filter((v): v is Uint8Array => v instanceof Uint8Array && v[0] === 1)
      act(() => socket.sync(collab.documentId, undefined, true))
      vi.useFakeTimers()
      await act(async () => {
        editor!.commands.insertContent({ type: 'text', text: 'x'.repeat(MAX_COLLABORATION_FRAME_BYTES) })
        await vi.advanceTimersByTimeAsync(400)
      })
      expect(editor!.getText().length).toBeGreaterThan(MAX_COLLABORATION_FRAME_BYTES)
      expect(frames().length).toBe(0)
      expect.soft(screen.getByRole('alert').textContent).toContain('too large to save')
      act(() => fireEvent.click(screen.getByRole('button', { name: 'Retry save' })))
      expect(screen.getByRole('alert').textContent).toContain('too large to save')
      await act(async () => {
        editor!.commands.undo()
        await vi.advanceTimersByTimeAsync(400)
      })
      expect(editor!.getText()).toBe('Original')
      expect(frames().length).toBeGreaterThan(0)
      expect(frames().every(frame => frame.byteLength <= MAX_COLLABORATION_FRAME_BYTES)).toBe(true)
      act(() => frames().forEach(frame => socket.onmessage?.({ data: frame.buffer })))
      expect(screen.queryByRole('alert')).toBeNull()
      expect(clear).toHaveBeenCalled()
    } finally {
      stage.mockRestore()
      seal.mockRestore()
      clear.mockRestore()
    }
  })

  it('includes unacknowledged document edits in the logout deadline', async () => {
    let editor: Editor | null = null
    const document = { ...collab, issueId: undefined, documentBody: vi.fn() }
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={document}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    vi.useFakeTimers()
    await act(async () => {
      editor!.commands.insertContent('Edit ')
      const saving = flushBeforeSessionEnd(100)
      await vi.advanceTimersByTimeAsync(100)
      expect(await saving).toBe(false)
    })
  })

  it('keeps continued typing through a description refusal, blur and Retry', async () => {
    let refuse!: () => void
    const persist = vi.fn().mockImplementationOnce(() => new Promise((_, reject) => { refuse = () => reject(new Error('offline')) }))
      .mockRejectedValueOnce(new Error('offline')).mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    vi.useFakeTimers()
    const field = screen.getByRole('textbox')
    await act(async () => {
      editor!.commands.insertContent('First ')
      fireEvent.blur(field)
      await vi.advanceTimersByTimeAsync(0)
    })
    expect(persist).toHaveBeenCalledOnce()
    await act(async () => {
      fireEvent.focus(field)
      editor!.commands.insertContent('Second ')
      refuse()
    })
    await act(async () => { fireEvent.blur(field) })
    expect(field).toHaveTextContent('First Second Original')
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Retry save' })) })
    expect(persist.mock.calls.map(([snapshot]) => snapshot.markdown)).toEqual(['First Original', 'First Second Original', 'First Second Original'])
  })

  it('offers Retry for a refused description', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
    const fetch = vi.fn(async () => new Response(null, { status: 503 }))
    vi.stubGlobal('fetch', fetch)
    try {
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'other' }))
      await act(async () => {
        editor!.commands.insertContent('Edit ')
        expect(await flushBeforeSessionEnd()).toBe(false)
      })
      expect(persist).not.toHaveBeenCalled()
      fetch.mockResolvedValueOnce(Response.json({ user: viewer }))
      await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Retry save' })) })
      expect(persist).toHaveBeenCalledOnce()
      expect(persist.mock.calls[0][0].markdown).toContain('Edit')
    } finally { stop() }
  })

  it('reports a failed description save at logout', async () => {
    const persist = vi.fn().mockRejectedValue(new Error('offline'))
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    await act(async () => {
      editor!.commands.insertContent('Edit ')
      const saved = await flushBeforeSessionEnd()
      expect(persist).toHaveBeenCalledOnce()
      expect(saved).toBe(false)
    })
  })

  it('does not start the description timer save after a peer ends the session', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    vi.useFakeTimers()
    await act(async () => {
      editor!.commands.insertContent('Last ')
      clearSessionCaches()
      await vi.advanceTimersByTimeAsync(1500)
    })
    expect(persist).not.toHaveBeenCalled()
  })

  it('renders Heading 1 from Markdown', async () => {
    render(<IssueDescriptionEditor value={'# Title one'}/>)
    expect(await screen.findByRole('heading', { level: 1, name: 'Title one' })).toBeVisible()
  })

  it('renders Markdown images in the issue body', async () => {
    render(<IssueDescriptionEditor value={'Intro\n\n![Diagram](https://example.com/diagram.png)\n\nOutro'}/>)
    const image = await screen.findByRole('img', { name: 'Diagram' })
    expect(image).toHaveAttribute('src', 'https://example.com/diagram.png')
    expect(image.closest('.description-image-node')).toBeTruthy()
  })

  it('pastes an image file into the description and uploads it', async () => {
    const upload = vi.fn().mockResolvedValue('https://flow.test/uploads/shot.png')
    URL.createObjectURL = vi.fn(() => 'blob:flow-image')
    URL.revokeObjectURL = vi.fn()
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="" editorRef={value => { editor = value }} onInsertImage={upload}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    const file = new File([new Uint8Array([137, 80, 78, 71])], 'shot.png', { type: 'image/png' })
    insertImageFiles(editor!.view, [file], upload)
    await waitFor(() => expect(upload).toHaveBeenCalledWith(file))
    // An uploaded picture has no alt text (the viewer then shows no caption), so it is found by its class.
    await waitFor(() => expect(document.querySelector('img.description-image')).toHaveAttribute('src', 'https://flow.test/uploads/shot.png'))
  })

  it('opens an image context menu with copy, download, crop, comment, and delete', async () => {
    const comment = vi.fn()
    URL.createObjectURL = vi.fn(() => 'blob:flow-image')
    URL.revokeObjectURL = vi.fn()
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value={'![shot](https://flow.test/uploads/shot.png)'} editorRef={value => { editor = value }} selectionActions={{ onComment: comment }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    fireEvent.contextMenu(screen.getByRole('img', { name: 'shot' }))
    expect(screen.getByRole('menuitem', { name: 'Crop image' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Download' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Copy image' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Copy link' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Add comment' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Delete' })).toBeVisible()
    fireEvent.click(screen.getByRole('menuitem', { name: 'Add comment' }))
    expect(comment).toHaveBeenCalledWith(expect.objectContaining({ text: 'shot', src: 'https://flow.test/uploads/shot.png' }))
  })

  it('hides Crop image and Delete from the image menu and toolbar when the description is read-only', async () => {
    let editor: Editor | null = null
    render(<IssueDescriptionEditor readOnly value={'![shot](https://flow.test/uploads/shot.png)'} editorRef={value => { editor = value }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    expect(document.querySelector<HTMLButtonElement>('.description-image-toolbar button[aria-label="Crop image"]')?.hidden).toBe(true)
    fireEvent.contextMenu(screen.getByRole('img', { name: 'shot' }))
    expect(screen.getByRole('menuitem', { name: 'Copy link' })).toBeVisible()
    expect(screen.queryByRole('menuitem', { name: 'Crop image' })).not.toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: 'Delete' })).not.toBeInTheDocument()
  })

  it('views an image from its Full screen action and deletes it from the context menu', async () => {
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value={'![shot](https://flow.test/uploads/shot.png)'} editorRef={value => { editor = value }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    fireEvent.click(screen.getByRole('button', { name: 'Full screen' }))
    expect(screen.getByRole('dialog', { name: 'View image' })).toBeVisible()
    fireEvent.click(screen.getByRole('dialog', { name: 'View image' }))
    expect(screen.queryByRole('dialog', { name: 'View image' })).not.toBeInTheDocument()
    fireEvent.contextMenu(screen.getByRole('img', { name: 'shot' }))
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }))
    expect(screen.queryByRole('img', { name: 'shot' })).not.toBeInTheDocument()
  })

  it('waits for a full description before creating Y.Doc and preserves Markdown formatting', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    const ref = (value: Editor | null) => { editor = value }
    const view = render(<IssueDescriptionEditor loading value="" editorRef={ref} collaboration={{ ...collab, onPersist: persist }}/>)
    expect(screen.queryByRole('textbox')).not.toBeInTheDocument()
    expect(Socket.instances).toHaveLength(0)
    view.rerender(<IssueDescriptionEditor value={'## MCP body\n\n**Important** content'} editorRef={ref} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    expect(screen.getByRole('heading', { level: 2 })).toHaveTextContent('MCP body')
    expect(screen.getByText('Important').tagName).toBe('STRONG')
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    fireEvent.blur(screen.getByRole('textbox'))
    expect(persist).not.toHaveBeenCalled()
    expect(Socket.instances[0].sent.filter(value => value instanceof Uint8Array && value[0] === 1)).toHaveLength(0)
  })

  it('ignores remote transactions and never persists an unedited blur', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    const change = vi.fn()
    let editor: Editor | null = null
    const view = render(<IssueDescriptionEditor value="Remote body" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }} onChange={change}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    const snapshot = serializeDescription(editor!)
    act(() => Socket.instances[0].sync('document-1', snapshot.contentState))
    view.rerender(<IssueDescriptionEditor value="Remote body" collaboration={{ ...collab, documentVersion: 4, contentState: snapshot.contentState, onPersist: persist }} onChange={change}/>)
    fireEvent.blur(screen.getByRole('textbox'))
    expect(persist).not.toHaveBeenCalled()
    expect(change).not.toHaveBeenCalled()
  })

  it('does not publish synthetic trailing paragraphs when opening and selecting a Markdown list', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value={'# Shared content\n\n- first item\n- second item'} editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    act(() => { editor!.commands.setTextSelection(2) })
    fireEvent.focus(screen.getByRole('textbox'))
    fireEvent.blur(screen.getByRole('textbox'))
    expect(Socket.instances[0].sent.filter(value => value instanceof Uint8Array && value[0] === 1)).toHaveLength(0)
    expect(editor!.getJSON().content?.at(-1)?.type).toBe('bulletList')
    expect(persist).not.toHaveBeenCalled()
  })

  it('preserves unsaved edits on conflict, does not blindly retry, and loads replacement generations', async () => {
    const persist = vi.fn().mockRejectedValue(Object.assign(new Error('Version conflict'), { status: 409 }))
    let editor: Editor | null = null
    const view = render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    act(() => { editor!.commands.insertContent('Local addition ') })
    view.rerender(<IssueDescriptionEditor value="Concurrent server change" editorRef={value => { editor = value }} collaboration={{ ...collab, documentVersion: 4, onPersist: persist }}/>)
    fireEvent.blur(screen.getByRole('textbox'))
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('another session'))
    expect(persist.mock.calls[0][2]).toBe(3)
    expect(readDescriptionRecovery(descriptionRecoveryKey('test', 'issue-1', viewer.id))?.snapshot.markdown).toContain('Local addition')
    vi.useFakeTimers()
    await act(async () => { vi.advanceTimersByTime(5_000) })
    expect(persist).toHaveBeenCalledTimes(1)
    vi.useRealTimers()
    view.rerender(<IssueDescriptionEditor value="New MCP replacement" collaboration={{ ...collab, documentId: 'document-2', documentVersion: 4, onPersist: persist }}/>)
    await waitFor(() => expect(screen.getByRole('textbox')).toHaveTextContent('New MCP replacement'))
    expect(screen.getByRole('textbox')).not.toHaveTextContent('Original')
    expect(screen.getByRole('button', { name: 'Download local changes' })).toBeInTheDocument()
    expect(readDescriptionRecovery(descriptionRecoveryKey('test', 'issue-1', viewer.id))?.snapshot.markdown).toContain('Local addition')
  })

  it('keeps offline edits locally and saves only after reconnecting and merging server state', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => { editor!.commands.insertContent('Offline addition ') })
    fireEvent.blur(screen.getByRole('textbox'))
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('Retry when connected'))
    expect(persist).not.toHaveBeenCalled()
    act(() => Socket.instances[0].sync())
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(1))
    expect(persist.mock.calls[0][0].markdown).toContain('Offline addition')
    expect(persist.mock.calls[0][0].markdown).toContain('Original')
    expect(readDescriptionRecovery(descriptionRecoveryKey('test', 'issue-1', viewer.id))).toBeUndefined()
  })

  it('isolates Y.Doc sessions and recovery drafts across accounts and ignores ownerless legacy drafts', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    const view = render(<IssueDescriptionEditor value="Shared server body" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    const firstEditor = editor
    act(() => { editor!.commands.insertContent('Private unsaved change ') })
    const ownerKey = descriptionRecoveryKey('test', 'issue-1', viewer.id)
    expect(readDescriptionRecovery(ownerKey)?.snapshot.markdown).toContain('Private unsaved change')
    sessionStorage.setItem('flow:description-recovery:test:issue-1', sessionStorage.getItem(ownerKey)!)

    const otherViewer = { ...viewer, id: 'other-account', displayName: 'Other account' }
    view.rerender(<IssueDescriptionEditor value="Shared server body" editorRef={value => { editor = value }} collaboration={{ ...collab, viewer: otherViewer, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBe(firstEditor))
    await waitFor(() => expect(Socket.instances).toHaveLength(2))
    expect(Socket.instances[0].readyState).toBe(3)
    expect(screen.getByRole('textbox')).toHaveTextContent('Shared server body')
    expect(screen.getByRole('textbox')).not.toHaveTextContent('Private unsaved change')
    expect(screen.queryByRole('button', { name: 'Download local changes' })).not.toBeInTheDocument()
    expect(readDescriptionRecovery(descriptionRecoveryKey('test', 'issue-1', otherViewer.id))).toBeUndefined()
    expect(readDescriptionRecovery(ownerKey)?.snapshot.markdown).toContain('Private unsaved change')
    expect(persist).not.toHaveBeenCalled()
  })

  it('persists local Yjs undo operations with the next acknowledged document version', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Original" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    act(() => Socket.instances[0].sync())
    act(() => { editor!.commands.insertContent('Addition ') })
    fireEvent.blur(screen.getByRole('textbox'))
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(1))
    act(() => { editor!.commands.undo() })
    fireEvent.blur(screen.getByRole('textbox'))
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(2))
    expect(persist.mock.calls[1][0].markdown).toBe('Original')
    expect(persist.mock.calls[1][2]).toBe(4)
  })

  it('merges two real editors without echo-saving remote transactions or overwriting a conflicting snapshot', async () => {
    const firstPersist = vi.fn().mockResolvedValue(undefined)
    const secondPersist = vi.fn().mockRejectedValue(Object.assign(new Error('Another snapshot won'), { status: 409 }))
    const editors: Array<Editor | null> = [null, null]
    render(<>
      <IssueDescriptionEditor value="Shared body" editorRef={editor => { editors[0] = editor }} collaboration={{ ...collab, onPersist: firstPersist }}/>
      <IssueDescriptionEditor value="Shared body" editorRef={editor => { editors[1] = editor }} collaboration={{ ...collab, onPersist: secondPersist }}/>
    </>)
    await waitFor(() => expect(editors.every(Boolean)).toBe(true))
    await waitFor(() => expect(Socket.instances).toHaveLength(2))
    act(() => { Socket.instances[0].sync(); Socket.instances[1].sync() })
    act(() => {
      editors[0]!.commands.insertContent('First edit ')
      editors[1]!.commands.insertContent('Second edit ')
    })
    const frames = Socket.instances.flatMap(socket => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1))
    act(() => {
      for (const frame of frames) for (const socket of Socket.instances) socket.onmessage?.({ data: frame.buffer })
    })
    expect(editors[0]!.getJSON()).toEqual(editors[1]!.getJSON())
    expect(editors[0]!.getText()).toContain('First edit')
    expect(editors[0]!.getText()).toContain('Second edit')
    for (const textbox of screen.getAllByRole('textbox')) fireEvent.blur(textbox)
    await waitFor(() => expect(firstPersist).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(secondPersist).toHaveBeenCalledTimes(1))
    expect(firstPersist.mock.calls[0][0].document).toEqual(secondPersist.mock.calls[0][0].document)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('another session'))
    expect(secondPersist.mock.calls[0][2]).toBe(3)
  })

  async function mountEditorPair(secondPersist: (...args: unknown[]) => Promise<void>) {
    const firstPersist = vi.fn().mockResolvedValue(undefined)
    const editors: Array<Editor | null> = [null, null]
    const pair = (second = collab as typeof collab & { contentState?: string }) => <>
      <IssueDescriptionEditor value="Shared body" editorRef={editor => { editors[0] = editor }} collaboration={{ ...collab, onPersist: firstPersist }}/>
      <IssueDescriptionEditor value="Shared body" editorRef={editor => { editors[1] = editor }} collaboration={{ ...second, onPersist: secondPersist }}/>
    </>
    const view = render(pair())
    await waitFor(() => expect(editors.every(Boolean)).toBe(true))
    await waitFor(() => expect(Socket.instances).toHaveLength(2))
    act(() => { Socket.instances[0].sync(); Socket.instances[1].sync() })
    act(() => { editors[0]!.commands.insertContent('First edit ') })
    act(() => { editors[1]!.commands.insertContent('Second edit ') })
    // The first editor saves before the second one's frames reached it, as when two people type at once.
    fireEvent.blur(screen.getAllByRole('textbox')[0])
    await waitFor(() => expect(firstPersist).toHaveBeenCalledTimes(1))
    return { editors, firstPersist, firstSnapshot: firstPersist.mock.calls[0][0] as { contentState: string }, rerender: (second: typeof collab & { contentState?: string }) => view.rerender(pair(second)) }
  }

  it('a save that lost the race to another editor of the same document merges its snapshot and saves again', async () => {
    let firstState = ''
    const secondPersist = vi.fn(async () => {
      if (secondPersist.mock.calls.length === 1) throw Object.assign(new Error('This item changed in another session'), { status: 409, current: { documentContent: { id: 'document-1', version: 4, contentState: firstState } } })
    })
    const { firstSnapshot } = await mountEditorPair(secondPersist)
    firstState = firstSnapshot.contentState
    fireEvent.blur(screen.getAllByRole('textbox')[1])
    await waitFor(() => expect(secondPersist).toHaveBeenCalledTimes(2))
    const retried = secondPersist.mock.calls[1] as unknown as [{ markdown: string }, string[], number]
    expect(retried[2]).toBe(4)
    expect(retried[0].markdown).toContain('First edit')
    expect(retried[0].markdown).toContain('Second edit')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('follows a collaborator\'s saved version while it has unsaved edits, so its own save does not conflict', async () => {
    const secondPersist = vi.fn().mockResolvedValue(undefined)
    const { firstSnapshot, rerender } = await mountEditorPair(secondPersist)
    // The workspace stream delivers the first editor's save to the second while the second's edit is unsaved.
    rerender({ ...collab, documentVersion: 4, contentState: firstSnapshot.contentState })
    fireEvent.blur(screen.getAllByRole('textbox')[1])
    await waitFor(() => expect(secondPersist).toHaveBeenCalledTimes(1))
    expect(secondPersist.mock.calls[0][2]).toBe(4)
    expect(secondPersist.mock.calls[0][0].markdown).toContain('First edit')
    expect(secondPersist.mock.calls[0][0].markdown).toContain('Second edit')
  })

  it('clears the local backup after a save even when a collaborator\'s edit arrived after the last local one', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    const { editors } = await mountEditorPair(persist)
    const key = descriptionRecoveryKey('test', 'issue-1', viewer.id)
    expect(readDescriptionRecovery(key)?.snapshot.markdown).toContain('Second edit')
    const frames = Socket.instances[0].sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1)
    act(() => { for (const frame of frames) Socket.instances[1].onmessage?.({ data: frame.buffer }) })
    expect(editors[1]!.getText()).toContain('First edit')
    fireEvent.blur(screen.getAllByRole('textbox')[1])
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(readDescriptionRecovery(key)).toBeUndefined())
  })

  it('turns read-only, stops syncing and saving, and reloads the issue when the server revokes access', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    const onRevoked = vi.fn()
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Shared body" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist, onRevoked }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    const socket = Socket.instances[0]
    act(() => { socket.sync() })
    act(() => { editor!.commands.insertContent('Unsaved edit ') })
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.revoked', documentId: 'document-1', issueId: 'issue-1' }) }) })

    expect(onRevoked).toHaveBeenCalledTimes(1)
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('You no longer have access to this issue.'))
    expect(screen.getByRole('button', { name: 'Download local changes' })).toBeVisible()
    await waitFor(() => expect(editor!.isEditable).toBe(false))
    expect(socket.readyState).toBe(3)
    // No save and no reconnect: the server would refuse both.
    fireEvent.blur(screen.getByRole('textbox'))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(persist).not.toHaveBeenCalled()
    expect(Socket.instances).toHaveLength(1)
    // The local edit is still there to download.
    expect(editor!.getText()).toContain('Unsaved edit')
  })

  it('opens read-only for a viewer the server joins read-only, still showing collaborators\' edits, and never saves', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Shared body" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    const socket = Socket.instances[0]
    act(() => {
      socket.readyState = 1
      socket.onopen?.()
      socket.onmessage?.({ data: JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], readOnly: true }) })
    })
    await waitFor(() => expect(editor!.isEditable).toBe(false))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    fireEvent.blur(screen.getByRole('textbox'))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(persist).not.toHaveBeenCalled()
    expect(socket.sent.some(value => value instanceof Uint8Array && value[0] === 1)).toBe(false)
    // An editor upgrade arrives on the open socket: the editor becomes editable without reconnecting.
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.access', documentId: 'document-1', issueId: 'issue-1', readOnly: false }) }) })
    await waitFor(() => expect(editor!.isEditable).toBe(true))
    expect(Socket.instances).toHaveLength(1)
  })

  it('turns read-only when the viewer is downgraded, keeps unsaved edits downloadable, and saves them after an upgrade', async () => {
    const persist = vi.fn().mockResolvedValue(undefined)
    let editor: Editor | null = null
    render(<IssueDescriptionEditor value="Shared body" editorRef={value => { editor = value }} collaboration={{ ...collab, onPersist: persist }}/>)
    await waitFor(() => expect(editor).not.toBeNull())
    await waitFor(() => expect(Socket.instances).toHaveLength(1))
    const socket = Socket.instances[0]
    act(() => { socket.sync() })
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.access', documentId: 'document-1', issueId: 'issue-1', readOnly: true }) }) })
    await waitFor(() => expect(editor!.isEditable).toBe(false))
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()

    // An edit made before the downgrade reached this tab is refused by the server.
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.access', documentId: 'document-1', readOnly: false }) }) })
    await waitFor(() => expect(editor!.isEditable).toBe(true))
    await new Promise(resolve => setTimeout(resolve, 20))
    persist.mockClear()
    act(() => { editor!.commands.insertContent('Late edit ') })
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.readonly', documentId: 'document-1', issueId: 'issue-1' }) }) })
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('You can no longer edit this.'))
    expect(screen.getByRole('button', { name: 'Download local changes' })).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Retry save' })).not.toBeInTheDocument()
    expect(editor!.isEditable).toBe(false)
    fireEvent.blur(screen.getByRole('textbox'))
    await new Promise(resolve => setTimeout(resolve, 20))
    expect(persist).not.toHaveBeenCalled()

    const framesBefore = socket.sent.filter(value => value instanceof Uint8Array && value[0] === 1).length
    act(() => { socket.onmessage?.({ data: JSON.stringify({ type: 'document.access', documentId: 'document-1', readOnly: false }) }) })
    await waitFor(() => expect(persist).toHaveBeenCalledTimes(1))
    expect(persist.mock.calls[0][0].markdown).toContain('Late edit')
    // The refused edit is sent again.
    expect(socket.sent.filter(value => value instanceof Uint8Array && value[0] === 1).length).toBeGreaterThan(framesBefore)
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument())
  })
})
