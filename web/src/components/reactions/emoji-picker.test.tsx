import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { EmojiPicker } from './emoji-picker'

it('names reaction groups and emoji in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><EmojiPicker onSelect={vi.fn()}/></I18nProvider>)
  await userEvent.setup().click(screen.getByRole('button'))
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
