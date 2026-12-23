import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { viewer } from '@/test/fixtures'
import type { Comment } from '@/types/flow'
import { ActivityTimeline } from './activity-timeline'

const root: Comment = { id: 'root', version: 1, body: 'Root comment', user: viewer, createdAt: '2026-09-01T00:00:00Z', reactions: {} }
const reply: Comment = { ...root, id: 'reply', body: 'Reply comment', parentId: 'root' }

function setup(viewerId: string, canModerate?: boolean) {
  const onDelete = vi.fn().mockResolvedValue(undefined)
  const { container } = render(<I18nProvider><ActivityTimeline events={[]} comments={[root, reply]} viewerId={viewerId} canModerate={canModerate} onReply={vi.fn()} onEdit={vi.fn()} onDelete={onDelete} onReaction={vi.fn()} onResolve={vi.fn()}/></I18nProvider>)
  const entries = async (id: string) => {
    const card = container.querySelector<HTMLElement>(`[data-activity-anchor="comment-${id}"]`)!
    await userEvent.click(within(card).getByRole('button', { name: 'Comment options' }))
    return screen.getAllByRole('menuitem').map(item => item.textContent)
  }
  return { entries, onDelete }
}

const shared = ['Copy link to comment', 'Copy content as Markdown']

it.each([['root', ['Resolve thread']], ['reply', []]])('lets an administrator delete the %s of someone else, not edit it', async (id, own) => {
  const { entries, onDelete } = setup('administrator', true)
  expect(await entries(id)).toEqual([...shared, ...own, 'Delete comment'])
  await userEvent.click(screen.getByRole('menuitem', { name: 'Delete comment' }))
  expect(onDelete).not.toHaveBeenCalled()
  const dialog = screen.getByRole('dialog', { name: 'Delete comment?' })
  await userEvent.click(within(dialog).getByRole('button', { name: /delete/i }))
  expect(onDelete).toHaveBeenCalledExactlyOnceWith(id)
})

it('offers neither entry to other people', async () => {
  const other = setup('someone-else')
  expect(await other.entries('root')).toEqual([...shared, 'Resolve thread'])
})

it.each([undefined, true])('offers the author both entries (administrator: %s)', async canModerate => {
  const { entries } = setup(viewer.id, canModerate)
  expect(await entries('reply')).toEqual([...shared, 'Edit comment', 'Delete comment'])
})
