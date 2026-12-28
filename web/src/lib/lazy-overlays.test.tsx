import { Suspense } from 'react'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { AgentChatPanel, BulkActionBar, CreateIssueDialog } from './route-pages'

vi.mock('@/components/agent/agent-chat-panel', () => ({ AgentChatPanel: () => <div>Agent</div> }))
vi.mock('@/components/issue/bulk-action-bar', () => ({ BulkActionBar: () => <div>Selection</div> }))
vi.mock('@/components/create-issue/create-issue-dialog', () => ({ CreateIssueDialog: () => <div>Composer</div> }))

it('opens the selection bar and agent chat without suspending their empty boundaries', async () => {
  const data = makeBootstrap()
  const Fallback = vi.fn(() => null)
  render(<>
    <Suspense fallback={<Fallback/>}>
      <BulkActionBar count={1} data={data} onUpdate={vi.fn()} onToggleLabel={vi.fn()} onDelete={vi.fn()} onClear={vi.fn()}/>
    </Suspense>
    <Suspense fallback={<Fallback/>}>
      <AgentChatPanel issues={[]} open onClose={vi.fn()}/>
    </Suspense>
  </>)
  await act(async () => { await Promise.all([BulkActionBar.preload(), AgentChatPanel.preload()]) })
  expect(screen.getByText('Selection')).toBeInTheDocument()
  expect(screen.getByText('Agent')).toBeInTheDocument()
  expect(Fallback).not.toHaveBeenCalled()
})

it('opens the composer during a preload without suspending its empty boundary', async () => {
  const Fallback = vi.fn(() => null)
  const loading = CreateIssueDialog.preload()
  const change = vi.fn()
  const show = (suspended: boolean) => <Suspense fallback={<Fallback/>}>
    <CreateIssueDialog open suspended={suspended} data={makeBootstrap()} onCreate={vi.fn()} onOpenChange={change}/>
  </Suspense>
  const view = render(show(true))
  fireEvent.keyDown(window, { key: 'Escape' })
  expect(change).not.toHaveBeenCalled()
  view.rerender(show(false))
  await act(() => loading)
  expect(screen.getByText('Composer')).toBeInTheDocument()
  expect(Fallback).not.toHaveBeenCalled()
})
