import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { beforeEach, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import type { BootstrapData, Release, ReleasePipeline } from '@/types/flow'
import { IssueReleasePicker } from './issue-release-picker'

const issue = makeIssue()
const pipeline = (n: number) => ({ id: `pipe-${n}`, slugId: `pipe-${n}`, name: `Pipeline ${n}`, type: 'scheduled', teamIds: [], stages: ['Planned'], stageStatuses: { Planned: 'planned' } }) as unknown as ReleasePipeline
const release = (id: string, pipelineId: string): Release => ({ id, slugId: id, name: `Release ${id}`, version: '', status: 'planned', pipelineId, issueIds: [issue.id], stage: 'Planned', updatedAt: '2026-09-01T00:00:00Z', createdAt: '2026-09-01T00:00:00Z' }) as unknown as Release

function setup(pipelines: ReleasePipeline[], releases: Release[]) {
  const data = makeBootstrap({ issues: [issue], releasePipelines: pipelines, releases } as Partial<BootstrapData>)
  render(<MemoryRouter><I18nProvider><IssueReleasePicker data={data} issue={issue} grouped/></I18nProvider></MemoryRouter>)
}

beforeEach(() => {
  localStorage.setItem('flow:locale', 'en-US')
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
})

it('keeps the release highlight during composition', async () => {
  setup([pipeline(1)], ['One', 'Two'].map(id => ({ ...release(id, 'pipe-1'), issueIds: [] })))
  await userEvent.click(screen.getByRole('button', { name: 'Set release' }))
  const input = screen.getByRole('searchbox')
  fireEvent.keyDown(input, { key: 'ArrowDown', isComposing: true })
  expect(screen.getByRole('option', { selected: true })).toHaveTextContent('Release One')
  fireEvent.keyDown(input, { key: 'ArrowDown' })
  expect(screen.getByRole('option', { selected: true })).toHaveTextContent('Release Two')
})

it('keeps the keyboard highlight through reordering and resets it for removal, search and reopening', async () => {
  const user = userEvent.setup()
  const items = ['One', 'Two', 'Three'].map(id => ({ ...release(id, 'pipe-1'), issueIds: [] }))
  const data = makeBootstrap({ issues: [issue], releasePipelines: [pipeline(1)] })
  const menu = (releases: Release[], current = issue) => <MemoryRouter><I18nProvider>
    <IssueReleasePicker data={{ ...data, releases }} issue={current} grouped/>
  </I18nProvider></MemoryRouter>
  const { rerender } = render(menu(items))
  const open = () => user.click(screen.getByRole('button', { name: 'Set release' }))
  const active = () => screen.getByRole('option', { selected: true })
  await open()
  const input = screen.getByRole('searchbox')
  await user.keyboard('{ArrowDown}')
  expect(active()).toHaveTextContent('Release Two')
  const sorted = [items[0], items[1], { ...items[2], updatedAt: '2026-10-01T00:00:00Z' }]
  rerender(menu(sorted))
  expect(input).toHaveFocus()
  expect(screen.getAllByRole('option')[0]).toHaveTextContent('Release Three')
  expect(active()).toHaveTextContent('Release Two')
  await user.keyboard('t')
  expect(active()).toHaveTextContent('Release Three')
  await user.keyboard('{ArrowDown}')
  expect(active()).toHaveTextContent('Release Two')
  rerender(menu([sorted[0], sorted[2]]))
  expect(active()).toHaveTextContent('Release Three')
  rerender(menu(sorted))
  await user.keyboard('{ArrowDown}{Escape}')
  await open()
  expect(active()).toHaveTextContent('Release Three')
  await user.keyboard('{ArrowDown}')
  expect(active()).toHaveTextContent('Release One')
  rerender(menu(sorted, makeIssue({ id: 'next' })))
  expect(active()).toHaveTextContent('Release Three')
})

it.each(['All pipelines…', 'Create new release'])('keeps the %s action highlighted on reorder and opens it on Enter', async action => {
  const user = userEvent.setup()
  const items = ['One', 'Two', 'Three'].map(id => ({ ...release(id, 'pipe-1'), issueIds: [] }))
  const data = makeBootstrap({ issues: [issue], releasePipelines: [pipeline(1)] })
  const menu = (releases: Release[]) => <MemoryRouter><I18nProvider>
    <IssueReleasePicker data={{ ...data, releases }} issue={issue} grouped/>
  </I18nProvider></MemoryRouter>
  const { rerender } = render(menu(items))
  await user.click(screen.getByRole('button', { name: 'Set release' }))
  const input = screen.getByRole('searchbox')
  if (action === 'Create new release') await user.keyboard('Rel')
  await user.keyboard('{End}')
  const option = screen.getByRole('option', { selected: true })
  expect(option).toHaveTextContent(action)
  rerender(menu([items[0], items[1], { ...items[2], updatedAt: '2026-10-01T00:00:00Z' }]))
  expect(input).toHaveFocus()
  expect(screen.getAllByRole('option')[0]).toHaveTextContent('Release Three')
  expect(screen.getByRole('option', { selected: true })).toBe(option)
  await user.keyboard('{Enter}')
  expect(option).toHaveAttribute('aria-expanded', 'true')
})

it('navigates only rendered options when the pipeline action is unavailable', async () => {
  const user = userEvent.setup()
  setup([], [{ ...release('One', ''), issueIds: [] }])
  await user.click(screen.getByRole('button', { name: 'Set release' }))
  const input = screen.getByRole('searchbox')
  await user.keyboard('{End}')
  expect(input).toHaveAttribute('aria-activedescendant', 'One')
  await user.keyboard('missing{ArrowDown}')
  expect(screen.getByText('No matching releases')).toBeVisible()
  expect(input).not.toHaveAttribute('aria-activedescendant')
  await user.clear(input)
  expect(input).toHaveAttribute('aria-activedescendant', 'One')
})

it('shows each release of a different pipeline on its own row with an open link', () => {
  setup([pipeline(1), pipeline(2)], [release('a', 'pipe-1'), release('b', 'pipe-2')])
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(2)
  expect(screen.getAllByRole('link', { name: 'Open release' })).toHaveLength(2)
})

it('groups releases of one pipeline into an "N releases" row', () => {
  setup([pipeline(1)], [release('a', 'pipe-1'), release('b', 'pipe-1')])
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(1)
  expect(screen.getByText('2 releases')).toBeVisible()
  expect(screen.queryByRole('link', { name: 'Open release' })).not.toBeInTheDocument()
})

it('shows three rows and hides the rest behind Show more', async () => {
  const pipelines = [1, 2, 3, 4, 5].map(pipeline)
  setup(pipelines, pipelines.map((item, index) => release(String(index), item.id)))
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(3)
  await userEvent.setup().click(screen.getByRole('button', { name: 'Show 2 more' }))
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(5)
  await userEvent.setup().click(screen.getByRole('button', { name: 'Show less' }))
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(3)
})

it('does not collapse four rows', () => {
  const pipelines = [1, 2, 3, 4].map(pipeline)
  setup(pipelines, pipelines.map((item, index) => release(String(index), item.id)))
  expect(document.querySelectorAll('.issue-release-pill')).toHaveLength(4)
})
