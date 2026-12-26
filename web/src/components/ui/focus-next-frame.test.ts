import { afterEach, expect, it } from 'vitest'
import { focusNextFrame } from './focus-next-frame'

afterEach(() => { document.body.innerHTML = '' })

it.each([['its own row', 'own', 'search'], ['a row of another menu', 'other', 'other']])('opens a submenu search after focus moves to %s', async (_name, moved, focused) => {
  document.body.innerHTML = `<button id="trigger"></button>
    <div role="menu"><button role="menuitem" id="other"></button></div>
    <div role="menu"><input id="search"><button role="menuitem" id="own"></button></div>`
  const element = (id: string) => document.getElementById(id)!
  element('trigger').focus()
  focusNextFrame(() => element('search'))
  element(moved).focus()
  await new Promise(requestAnimationFrame)
  expect(document.activeElement?.id).toBe(focused)
})

it('keeps focus on an unrelated menuitem outside any menu', async () => {
  document.body.innerHTML = '<input><button role="menuitem"></button>'
  const item = document.querySelector('button')!
  focusNextFrame(() => document.querySelector('input'))
  item.focus()
  await new Promise(requestAnimationFrame)
  expect(item).toHaveFocus()
})
