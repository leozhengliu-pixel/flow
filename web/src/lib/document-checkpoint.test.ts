import { describe, expect, it } from 'vitest'
import { checkpointRichJSON, checkpointSplice } from './document-checkpoint'

describe('document checkpoint splices', () => {
  it('uses UTF-8 byte offsets without splitting a surrogate pair', () => {
    expect(checkpointSplice('甲😀尾', '甲😁尾')).toEqual({ offset: 3, delete: 4, insert: '😁' })
    expect(checkpointSplice('abc😀', 'abc')).toEqual({ offset: 3, delete: 4, insert: '' })
    expect(checkpointSplice('abc', 'abc😀')).toEqual({ offset: 3, delete: 0, insert: '😀' })
  })

  it('matches canonical JSON and splices escaped text and small structural changes', () => {
    const before = checkpointRichJSON({ type: 'text', text: '甲' })
    const after = checkpointRichJSON({ type: 'text', text: '甲&' })
    expect(after).toBe('{"text":"甲\\u0026","type":"text"}')
    expect(checkpointSplice(before, after)).toEqual({ offset: 12, delete: 0, insert: '\\u0026' })
    expect(checkpointSplice(before, checkpointRichJSON({ type: 'paragraph', text: '甲' }))).toEqual({
      offset: 22, delete: 4, insert: 'paragraph',
    })
  })

  it('falls back when edits span more than a compact patch', () => {
    expect(checkpointSplice('A' + 'x'.repeat(60_000) + 'A', 'B' + 'x'.repeat(60_000) + 'B')).toBeUndefined()
  })
})
