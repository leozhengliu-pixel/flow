import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { EmojiPicker } from './emoji-picker'

it('keeps focus in the next picker when the previous one finishes closing', async ({ onTestFinished }) => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  render(<I18nProvider><EmojiPicker onSelect={vi.fn()}/><EmojiPicker onSelect={vi.fn()}/></I18nProvider>)
  const [first, second] = screen.getAllByRole('button', { name: 'Add reaction' })
  fireEvent.click(first)
  fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Escape' })
  fireEvent.click(second)
  const search = screen.getByRole('textbox')
  expect(search).toHaveFocus()
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(search).toHaveFocus()
  fireEvent.keyDown(search, { key: 'Escape' })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(second).toHaveFocus()
})

it('names the reaction dialog, groups and emoji in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><EmojiPicker onSelect={vi.fn()}/></I18nProvider>)
  await userEvent.setup().click(screen.getByRole('button'))
  expect(screen.getByRole('dialog')).toHaveAccessibleName('添加回应')
  expect.soft(screen.queryByText('手势')).toBeInTheDocument()
  expect.soft(screen.queryByText('物品与符号')).toBeInTheDocument()
  expect.soft(screen.queryAllByLabelText('表情 8').length).toBeGreaterThan(0)
  expect(screen.getAllByTitle('点赞')[0]).toHaveAccessibleName('点赞')
})

it.for([['点赞', '👍'], ['火箭', '🚀'], ['+1', '👍'], ['🚀', '🚀']])('selects a reaction by name, alias or glyph for %s', async ([query, emoji], { onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const onSelect = vi.fn()
  const user = userEvent.setup()
  render(<I18nProvider><EmojiPicker onSelect={onSelect}/></I18nProvider>)
  await user.click(screen.getByRole('button'))
  await user.type(screen.getByRole('textbox'), query)
  const name = emoji === '👍' ? '点赞' : '火箭'
  const result = screen.queryByTitle(name)
  expect(result).toHaveAccessibleName(name)
  await user.click(result!)
  expect(onSelect).toHaveBeenCalledWith(emoji)
})

it.for(['zh-CN', 'en-US'])('gives every reaction one searchable name in %s', async (locale, { onTestFinished }) => {
  localStorage.setItem('flow:locale', locale)
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const user = userEvent.setup()
  render(<I18nProvider><EmojiPicker onSelect={vi.fn()}/></I18nProvider>)
  await user.click(screen.getByRole('button'))
  const buttons = [...document.querySelectorAll<HTMLButtonElement>('.emoji-group button')]
  const pairs = buttons.map(button => [button.textContent, button.title] as const)
  expect.soft(new Set(pairs.map(([glyph]) => glyph)).size).toBe(new Set(pairs.map(([, title]) => title)).size)
  const names = new Map(pairs)
  expect.soft(buttons.every(button => button.title === names.get(button.textContent) && button.title === button.getAttribute('aria-label'))).toBe(true)
  await user.type(screen.getByRole('textbox'), screen.getAllByText('🙂')[0].title)
  expect([...document.querySelectorAll('.emoji-group button')].map(button => button.textContent)).toEqual(['🙂'])
})
