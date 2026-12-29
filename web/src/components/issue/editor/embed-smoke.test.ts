import { Editor } from '@tiptap/core'
import StarterKit from '@tiptap/starter-kit'
import { Markdown } from '@tiptap/markdown'
import { afterEach, describe, expect, it } from 'vitest'
import { DescriptionCallout } from '@/components/editor/callout'
import { DescriptionDiagram } from './diagram-extension'
import { DescriptionFile, DescriptionVideo, insertEmbedFiles } from './file-extension'
import { structuredBlocks } from './structured-blocks'

describe('description embeds', () => {
  let editor: Editor
  afterEach(() => editor?.destroy())

  it('registers callout, diagram, file, and video nodes', () => {
    expect(DescriptionCallout.name).toBe('callout')
    expect(DescriptionDiagram.name).toBe('diagram')
    expect(DescriptionFile.name).toBe('file')
    expect(DescriptionVideo.name).toBe('video')
  })

  it('parses a cyan callout from Markdown', () => {
    editor = new Editor({
      extensions: [StarterKit, Markdown, DescriptionCallout, ...structuredBlocks],
      content: ':::callout{cyan}\nNote me\n:::',
      contentType: 'markdown',
    })
    expect(editor.getJSON().content?.[0]?.type).toBe('callout')
    expect(editor.getText()).toContain('Note me')
  })

  it('inserts file and diagram nodes', () => {
    editor = new Editor({
      extensions: [StarterKit, Markdown, DescriptionFile, DescriptionDiagram],
      content: '<p></p>',
    })
    editor.commands.setContent({
      type: 'doc',
      content: [
        { type: 'file', attrs: { src: '/uploads/spec.pdf', title: 'spec.pdf', size: 2048, contentType: 'application/pdf' } },
        { type: 'diagram', attrs: { source: 'flowchart TD\n    A-->B' } },
      ],
    })
    const types = editor.getJSON().content?.map(node => node.type)
    expect(types).toEqual(expect.arrayContaining(['file', 'diagram']))
  })

  it('renders the file card with name, size, type icon and a download action but no remove control', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({
      element: host,
      extensions: [StarterKit, Markdown, DescriptionFile],
      content: '::file[spec.md](/uploads/asset_1.md){size="9351" type="text/markdown"}\n\n::file[report.pdf](/uploads/asset_2.pdf){size="193" type="application/pdf"}',
      contentType: 'markdown',
    })
    const cards = host.querySelectorAll('.description-file-node')
    expect(cards).toHaveLength(2)
    expect(cards[0].querySelector('.description-file-name')?.textContent).toBe('spec.md')
    expect(cards[0].querySelector('.description-file-meta')?.textContent).toBe('9.13 KB')
    expect(cards[1].querySelector('.description-file-meta')?.textContent).toBe('193 B')
    expect([...cards[0].querySelectorAll('.description-file-toolbar button')].map(button => button.getAttribute('aria-label'))).toEqual(['Copy link', 'Download', 'Full screen'])
    expect(cards[0].querySelector('.description-file-remove')).toBeNull()
    expect(cards[0].querySelector('a')).toBeNull()
    expect(cards[0].querySelector('.description-file-preview')).toBeNull()
    expect(cards[1].querySelector('.description-file-preview canvas')).not.toBeNull()
    expect(cards[1].classList.contains('has-preview')).toBe(true)
    expect(cards[0].querySelector('.description-file-icon path')?.getAttribute('d')).not.toBe(cards[1].querySelector('.description-file-icon path')?.getAttribute('d'))
    expect(editor.getMarkdown()).toContain('::file[spec.md](/uploads/asset_1.md){size="9351" type="text/markdown"}')
    host.remove()
  })

  it('gives every file card Copy link and Download, and a PDF card Full screen as well', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({
      element: host,
      extensions: [StarterKit, Markdown, DescriptionFile],
      content: '::file[spec.md](/uploads/asset_1.md){size="9351" type="text/markdown"}\n\n::file[report.pdf](/uploads/asset_2.pdf){size="193" type="application/pdf"}',
      contentType: 'markdown',
    })
    const cards = host.querySelectorAll('.description-file-node')
    const visible = (card: Element) => [...card.querySelectorAll<HTMLButtonElement>('.description-file-toolbar button')].filter(button => !button.hidden).map(button => button.getAttribute('aria-label'))
    expect(visible(cards[1])).toEqual(['Copy link', 'Download', 'Full screen'])
    expect(visible(cards[0])).toEqual(['Copy link', 'Download'])
    expect(cards[1].querySelector('.description-file-toolbar button')?.getAttribute('data-tooltip-text')).toBe('Copy link')
    host.remove()
  })

  it('offers Copy link and Download but no Delete on a read-only file card', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({
      element: host,
      editable: false,
      extensions: [StarterKit, Markdown, DescriptionFile],
      content: '::file[spec.md](/uploads/asset_1.md){size="9351" type="text/markdown"}',
      contentType: 'markdown',
    })
    host.querySelector('.description-file-node')?.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 10, clientY: 10 }))
    const labels = [...document.querySelectorAll('.description-image-menu button')].map(button => button.getAttribute('aria-label'))
    expect(labels).toEqual(['Copy link', 'Download'])
    document.querySelector('.description-image-menu')?.remove()
    host.remove()
  })

  it('shows an audio file as a player and a file still uploading with its progress strip', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({
      element: host,
      extensions: [StarterKit, Markdown, DescriptionFile],
      content: '::file[sound.mp3](/uploads/asset_3.mp3){size="32617" type="audio/mpeg"}\n\n::file[big.bin](blob:flow-upload){size="100" type="application/octet-stream"}',
      contentType: 'markdown',
    })
    const cards = host.querySelectorAll('.description-file-node')
    expect(cards[0].classList.contains('is-audio')).toBe(true)
    expect(cards[1].classList.contains('is-uploading')).toBe(true)
    host.remove()
  })

  it('deletes a PDF card from its context menu as one undoable step and omits the preview strip when configured', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({
      element: host,
      extensions: [StarterKit, Markdown, DescriptionFile.configure({ preview: false })],
      content: '::file[report.pdf](/uploads/asset_2.pdf){size="193" type="application/pdf"}',
      contentType: 'markdown',
    })
    expect(host.querySelector('.description-file-preview')).toBeNull()
    expect(host.querySelector('.description-file-node')?.classList.contains('has-preview')).toBe(false)
    host.querySelector('.description-file-node')?.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 10, clientY: 10 }))
    const remove = [...document.querySelectorAll<HTMLButtonElement>('.description-image-menu button')].find(button => button.getAttribute('aria-label') === 'Delete')
    remove?.click()
    expect(host.querySelector('.description-file-node')).toBeNull()
    expect(editor.getJSON().content?.some(node => node.type === 'file')).toBe(false)
    editor.commands.undo()
    expect(editor.getJSON().content?.some(node => node.type === 'file')).toBe(true)
    host.remove()
  })

  it('keeps picked files in order', () => {
    const host = document.createElement('div')
    document.body.append(host)
    editor = new Editor({ element: host, extensions: [StarterKit, Markdown, DescriptionFile], content: '<p>text</p>' })
    const original = URL.createObjectURL
    let count = 0
    URL.createObjectURL = () => `blob:test/${count++}`
    try {
      insertEmbedFiles(editor.view, ['a.bin', 'b.bin', 'c.bin'].map(name => new File(['x'], name)))
    } finally {
      URL.createObjectURL = original
    }
    const names = [...host.querySelectorAll('.description-file-name')].map(node => node.textContent)
    expect(names).toEqual(['a.bin', 'b.bin', 'c.bin'])
    host.remove()
  })

  it('replaces uploading file placeholders even when the editor remounts before or after the upload resolves', async () => {
    const firstHost = document.createElement('div')
    const secondHost = document.createElement('div')
    const thirdHost = document.createElement('div')
    document.body.append(firstHost, secondHost, thirdHost)
    const originalCreate = URL.createObjectURL
    const originalRevoke = URL.revokeObjectURL
    let count = 0
    URL.createObjectURL = () => `blob:remount/${count++}`
    URL.revokeObjectURL = () => {}
    let replacement: Editor | undefined
    let deferred: Editor | undefined
    try {
      let finishFirst!: (url: string) => void
      let finishSecond!: (url: string) => void
      const firstUpload = new Promise<string>(resolve => { finishFirst = resolve })
      const secondUpload = new Promise<string>(resolve => { finishSecond = resolve })
      editor = new Editor({ element: firstHost, extensions: [StarterKit, Markdown, DescriptionFile], content: '<p>text</p>' })
      insertEmbedFiles(editor.view, [new File(['a'], 'first.pptx')], () => firstUpload)
      insertEmbedFiles(editor.view, [new File(['b'], 'second.pptx')], () => secondUpload)
      const firstSnapshot = editor.getJSON()
      editor.destroy()

      // Case 1: upload settles while the replacement editor already holds the blob node.
      replacement = new Editor({ element: secondHost, extensions: [StarterKit, Markdown, DescriptionFile], content: firstSnapshot })
      finishFirst('/uploads/first.pptx')
      await new Promise(resolve => setTimeout(resolve, 0))
      const cardOne = secondHost.querySelectorAll('.description-file-node')[0]
      expect(cardOne.classList.contains('is-uploading')).toBe(false)
      expect(replacement.getMarkdown()).toContain('/uploads/first.pptx')
      const midSnapshot = replacement.getJSON()
      replacement.destroy()

      // Case 2: upload settles while no editor is mounted; a later view syncs the blob node into the doc.
      finishSecond('/uploads/second.pptx')
      await new Promise(resolve => setTimeout(resolve, 0))
      deferred = new Editor({ element: thirdHost, extensions: [StarterKit, Markdown, DescriptionFile], content: '<p>empty</p>' })
      deferred.commands.setContent(midSnapshot)
      const cards = [...thirdHost.querySelectorAll('.description-file-node')]
      expect(cards.map(card => card.classList.contains('is-uploading'))).toEqual([false, false])
      expect(deferred.getMarkdown()).toContain('/uploads/second.pptx')
    } finally {
      URL.createObjectURL = originalCreate
      URL.revokeObjectURL = originalRevoke
      replacement?.destroy()
      deferred?.destroy()
      firstHost.remove()
      secondHost.remove()
      thirdHost.remove()
    }
  })
})
