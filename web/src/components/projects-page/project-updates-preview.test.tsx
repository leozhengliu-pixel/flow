import { parseAppRoute } from "@/lib/app-routes"
import { Editor } from '@tiptap/core'
import { editorViewport } from '@/test/editor-viewport'
import { act, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import { useEntityUpdatesLoader } from '@/lib/entity-updates'
import type { BootstrapData, ProjectUpdate } from '@/types/flow'

const api = vi.hoisted(() => ({ listProjectUpdates: vi.fn(), fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/api')>(), ...api }))

import { resetAgentRecordCache } from '@/components/agent/agent-entity-fetch'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import { ProjectUpdatesPreview } from './project-updates-preview'

beforeEach(() => {
  for (const mock of [api.fetchIssueRecord, api.listProjectRecords, api.listIssueRecords]) mock.mockReset()
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  resetAgentRecordCache()
  stubEditorEnvironment()
})
afterEach(() => { vi.unstubAllGlobals() })

function Panel({ data, onClose, onComment, onCreate, updates = [] }: { data: ReturnType<typeof mentionFixture>; onClose: () => void; onComment?: (projectId: string, updateId: string, body: string) => Promise<ProjectUpdate>; onCreate?: (projectId: string, input: { body: string }) => Promise<ProjectUpdate>; updates?: ProjectUpdate[] }) {
  const [project] = useState(data.projects[0])
  return <MentionShell data={data}><ProjectUpdatesPreview onClose={onClose} onComment={onComment} onCreate={onCreate} project={project} updates={updates} viewer={data.users[0]}/></MentionShell>
}

describe('ProjectUpdatesPreview mentions', () => {
  it('mounts just the nearby update and comment while retaining the reply draft', async () => {
    const show = editorViewport()
    const data = mentionFixture()
    const user = data.viewer
    const createdAt = new Date().toISOString()
    const comments = Array.from({ length: 10 }, (_, i) => ({
      id: String(i), version: 1, body: `**Reply ${i}**`, user, createdAt, reactions: {},
    }))
    const updates: ProjectUpdate[] = Array.from({ length: 20 }, (_, i) => ({
      id: String(i), projectId: data.projects[0].id, user, createdAt, health: 'onTrack', body: `**Update ${i}**`,
      comments: i ? [] : comments, reactions: {}, attachments: [],
    }))
    const mounts = vi.spyOn(Editor.prototype, 'mount')
    try {
      render(<Panel data={data} updates={updates} onClose={vi.fn()} onComment={vi.fn()}/>)
      const first = screen.getByText('Update 0').closest('article')!
      const last = screen.getByText('Update 19').closest('article')!
      expect(mounts).not.toHaveBeenCalled()
      show([first])
      expect(mounts).toHaveBeenCalledTimes(1)
      const reader = userEvent.setup()
      await reader.click(within(first).getByRole('button', { name: '10 comments' }))
      const box = await screen.findByRole('textbox', { name: 'Add comment' })
      expect(screen.getByText('Reply 9').tagName).toBe('STRONG')
      expect(mounts).toHaveBeenCalledTimes(2)
      await reader.click(box)
      await reader.keyboard('unsent')
      show([last])
      show([screen.getByText('Reply 9').closest('article')!])
      expect(mounts).toHaveBeenCalledTimes(4)
      expect(box).toHaveFocus()
      expect(box).toHaveTextContent('unsent')
    } finally { mounts.mockRestore() }
  })

  it('posts a project update holding a mention and a pasted Flow URL without closing the panel', async () => {
    const user = userEvent.setup()
    const data = mentionFixture()
    const onClose = vi.fn()
    const onCreate = vi.fn().mockResolvedValue({})
    render(<Panel data={data} onClose={onClose} onCreate={onCreate}/>)

    await user.click(screen.getAllByRole('button', { name: 'Write project update' })[0])
    const box = await screen.findByRole('textbox', { name: 'Project update' })
    await waitFor(() => expect(box).toHaveFocus())
    await user.keyboard('Plan: @Launch')
    await user.click(await screen.findByRole('option', { name: /Launch plan/ }))
    expect(onClose).not.toHaveBeenCalled()
    pasteText(box, `${window.location.origin}${mentionUrls.initiative}`)
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="initiative"]')).toHaveTextContent('Roadmap'))
    await user.click(screen.getByRole('button', { name: 'Post update' }))

    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    const body = onCreate.mock.calls[0][1].body as string
    expect(body).toContain('[Launch plan](/workspace/document/plan-abc)')
    expect(body).toContain(`[Roadmap](${mentionUrls.initiative})`)
  })

  it('shows the mention chip when an update is edited again and comments with a mention', async () => {
    const user = userEvent.setup()
    const data = mentionFixture()
    const onComment = vi.fn().mockResolvedValue({})
    const update = { id: 'update-1', projectId: data.projects[0].id, body: 'See [Launch plan](/workspace/document/plan-abc)', health: 'onTrack', createdAt: new Date().toISOString(), user: data.users[0], comments: [], reactions: {} } as unknown as ProjectUpdate
    render(<Panel data={data} onClose={vi.fn()} onComment={onComment} updates={[update]}/>)

    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Edit' }))
    const box = await screen.findByRole('textbox', { name: 'Project update' })
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
    await user.click(screen.getByRole('button', { name: 'Cancel' }))

    await user.click(screen.getByRole('button', { name: '0 comments' }))
    const comment = await screen.findByRole('textbox', { name: 'Add comment' })
    await user.click(comment)
    await user.keyboard('Thanks @Road')
    await user.click(await screen.findByRole('option', { name: /Roadmap/ }))
    await user.keyboard('{Control>}{Enter}{/Control}')
    await waitFor(() => expect(onComment).toHaveBeenCalledWith(data.projects[0].id, 'update-1', 'Thanks [Roadmap](/workspace/initiative/roadmap/overview)'))
    await waitFor(() => expect(within(comment).queryByText('Roadmap')).toBeNull())
  })
})

it('opens the copied project preview at the selected update', async () => {
  const user = userEvent.setup()
  const data = mentionFixture()
  const project = data.projects[0]
  const update: ProjectUpdate = { id: 'project_update_1798400000000000000_0123456789', projectId: project.id, body: 'Notes', health: 'onTrack', createdAt: new Date().toISOString(), user: data.users[0], comments: [], reactions: {}, attachments: [] }
  render(<Panel data={data} onClose={vi.fn()} updates={[update]}/>)
  await user.click(screen.getByRole('button', { name: 'Open menu' }))
  await user.click(await screen.findByRole('menuitem', { name: 'Copy link' }))
  const url = new URL(await navigator.clipboard.readText())
  expect(parseAppRoute(url.pathname, url.search, '#' + update.id)).toMatchObject({ updateId: update.id })
  expect(parseAppRoute(url.pathname, url.search, url.hash)).toMatchObject({ kind: 'project', tab: 'activity', projectSlugId: project.slugId, updateId: update.id })
})

it('keeps confirmed comments and reactions through a history read started before the comment', async () => {
  const data = mentionFixture({ issueCollectionPaged: true })
  const project = data.projects[0]
  const user = data.viewer
  const createdAt = new Date().toISOString()
  const saved: ProjectUpdate = { id: 'new', projectId: project.id, body: 'Shipped', user, createdAt, health: 'onTrack', reactions: {}, comments: [], attachments: [] }
  const commented = { ...saved, comments: [{ id: 'c', version: 1, body: 'Thanks', user, createdAt, reactions: {} }] }
  const reacted = { ...commented, reactions: { '👍': [user.id] } }
  let initial!: (rows: ProjectUpdate[]) => void
  let old!: (rows: ProjectUpdate[]) => void
  let fresh!: (rows: ProjectUpdate[]) => void
  api.listProjectUpdates.mockReturnValueOnce(new Promise(resolve => { initial = resolve }))
    .mockReturnValueOnce(new Promise(resolve => { old = resolve }))
    .mockReturnValueOnce(new Promise(resolve => { fresh = resolve }))
  function Preview({ show }: { show: boolean }) {
    const [current, setData] = useState<BootstrapData | null>(data)
    useEntityUpdatesLoader(current, setData)
    return show && <MentionShell data={current!}><ProjectUpdatesPreview project={project} updates={current!.projectUpdates[project.id] ?? []}
      viewer={user} onClose={vi.fn()} onCreate={async () => saved} onComment={async () => commented} onReact={async () => reacted}/></MentionShell>
  }
  const view = render(<Preview show={false}/>)
  view.rerender(<Preview show/>)
  const reader = userEvent.setup()
  await reader.click(screen.getByRole('button', { name: 'Write project update' }))
  await reader.click(await screen.findByRole('textbox', { name: 'Project update' }))
  await reader.keyboard('Shipped')
  await reader.click(screen.getByRole('button', { name: 'Post update' }))
  await act(async () => initial([]))
  expect(api.listProjectUpdates).toHaveBeenCalledTimes(2)
  await reader.click(screen.getByRole('button', { name: '0 comments' }))
  await reader.click(await screen.findByRole('textbox', { name: 'Add comment' }))
  await reader.keyboard('Thanks')
  await reader.click(screen.getByRole('button', { name: 'Comment' }))
  expect(screen.getByRole('button', { name: '1 comments' })).toBeVisible()
  await reader.click(screen.getByRole('button', { name: 'Add reaction' }))
  await reader.click(screen.getAllByRole('button', { name: /thumbs up/ })[0])
  const check = () => {
    expect(screen.getByText('Thanks')).toBeVisible()
    expect(screen.getByRole('button', { name: /👍/, pressed: true })).toHaveTextContent('1')
  }
  check()
  await act(async () => old([saved]))
  check()
  await act(async () => fresh([reacted, { ...saved, id: 'prior', body: 'Earlier' }]))
  check()
  expect(screen.getByText('Earlier')).toBeVisible()
})
