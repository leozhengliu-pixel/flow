import { describe, expect, it, vi } from 'vitest'

import { descriptionImageSrcs, openDescriptionLightbox } from './image-extension'

describe('descriptionImageSrcs', () => {
  it('collects Markdown and document image sources', () => {
    const srcs = descriptionImageSrcs('See ![one](/uploads/a.png) and later', JSON.stringify({
      type: 'doc',
      content: [{ type: 'image', attrs: { src: '/uploads/b.png', alt: 'two' } }],
    }), { type: 'doc', content: [{ type: 'image', attrs: { src: '/uploads/c.png' } }] })
    expect([...srcs]).toEqual(expect.arrayContaining(['/uploads/a.png', '/uploads/b.png', '/uploads/c.png']))
  })
})

it('releases the fallback image key listener on replacement and click', ({ onTestFinished }) => {
  const added = vi.spyOn(document, 'addEventListener')
  const removed = vi.spyOn(document, 'removeEventListener')
  onTestFinished(() => {
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    added.mockRestore()
    removed.mockRestore()
  })
  const open = (src: string) => {
    openDescriptionLightbox(src)
    return added.mock.calls.filter(([name]) => name === 'keydown').at(-1)![1]
  }
  const first = open('/one.png')
  const second = open('/two.png')
  expect(removed).toHaveBeenCalledWith('keydown', first)
  const overlay = document.querySelector<HTMLElement>('.description-image-lightbox')!
  overlay.click()
  expect(overlay.isConnected).toBe(false)
  expect(removed).toHaveBeenCalledWith('keydown', second)
})
