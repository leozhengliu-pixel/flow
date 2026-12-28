import { Suspense } from 'react'
import { act, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { AgentChatPanel, BulkActionBar } from './route-pages'

vi.mock('@/components/agent/agent-chat-panel', () => ({ AgentChatPanel: () => <div>Agent</div> }))
vi.mock('@/components/issue/bulk-action-bar', () => ({ BulkActionBar: () => <div>Selection</div> }))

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
