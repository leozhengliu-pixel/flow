import { expect, it } from 'vitest'
import { renderMermaidPreview } from './mermaid-preview'

it('leaves no diagram graphics in the page when a detached preview rejects invalid source', async () => {
  const target = document.createElement('div')
  const children = [...document.body.children]
  await expect(renderMermaidPreview(target, 'not a diagram')).rejects.toThrow()
  expect([...document.body.children]).toEqual(children)
})
