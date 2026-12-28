import { act, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import * as dialog from '@/components/projects-page/new-project-dialog'
import { makeBootstrap, makeIssue, project, viewer } from '@/test/fixtures'
import * as relevance from '@/components/projects-page/projects-relevance'
import * as bodies from '@/lib/resource-bodies'
import { IssueProjectPicker } from './issue-project-picker'

describe('issue project list search', () => {
  it('reuses project ranking and skips dependency previews across ten title edits', async () => {
    const rank = vi.spyOn(relevance, 'sortProjectsByRelevance')
    const preview = vi.spyOn(bodies, 'projectSummaryText')
    onTestFinished(() => { rank.mockRestore(); preview.mockRestore() })
    const projects = Array.from({ length: 2500 }, (_, i) => ({ ...project, id: `p${i}`, name: `Project ${i}` }))
    const data = makeBootstrap({ projects, invitations: [], projectTemplates: [], agentSkills: [] })
    const picker = (title: string) => <I18nProvider><IssueProjectPicker issue={makeIssue({ title })} data={data} onUpdate={vi.fn()}/></I18nProvider>
    const { rerender } = render(picker(''))
    expect(rank).toHaveBeenCalledOnce()
    rank.mockClear()
    preview.mockClear()
    for (let i = 1; i <= 10; i++) rerender(picker('a'.repeat(i)))
    expect({ rankings: rank.mock.calls.length, previews: preview.mock.calls.length }).toEqual({ rankings: 0, previews: 0 })

    const user = userEvent.setup()
    await user.click(screen.getByRole('combobox', { name: 'Add to project' }))
    await user.click(screen.getByRole('option', { name: 'Create new project…' }))
    expect(screen.getByRole('dialog', { name: 'Create project' })).toBeInTheDocument()
    expect(preview).toHaveBeenCalledTimes(projects.length)
  })

  it('takes the ranking clock on opening without scheduling a refresh while closed or open', () => {
    const now = Date.parse('2026-12-03T00:00:00Z')
    vi.useFakeTimers({ now })
    const rank = vi.spyOn(relevance, 'sortProjectsByRelevance')
    const timeout = vi.spyOn(globalThis, 'setTimeout')
    onTestFinished(() => { timeout.mockRestore(); rank.mockRestore(); vi.useRealTimers() })
    const projects = [{ ...project, id: 'a', name: 'Alpha' }, { ...project, name: 'Zulu', createdAt: '2026-12-01T00:00:00Z' }]
    const data = makeBootstrap({ projects, projectTemplates: [] })
    const picker = (title: string) => <I18nProvider><IssueProjectPicker issue={makeIssue({ title })} data={data} onUpdate={vi.fn()}/></I18nProvider>
    const { rerender } = render(picker('a'))
    expect.soft(timeout).not.toHaveBeenCalledWith(expect.any(Function), 1)
    const trigger = screen.getByRole('combobox', { name: 'Add to project' })
    fireEvent.click(trigger)
    expect(screen.getAllByRole('option')[1]).toHaveTextContent('Zulu')
    rank.mockClear()
    act(() => { vi.advanceTimersByTime(1) })
    rerender(picker('ab'))
    expect.soft(rank).not.toHaveBeenCalled()
    expect.soft(screen.getAllByRole('option')[1]).toHaveTextContent('Zulu')
    fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Escape' })
    rank.mockClear()
    fireEvent.click(trigger)
    expect(rank).toHaveBeenCalledOnce()
    expect(screen.getAllByRole('option')[1]).toHaveTextContent('Alpha')
  })

  it.each([1,9])('keeps %i projects searchable and uses a compact empty query only for short lists', async count => {
    const user = userEvent.setup()
    const projects = Array.from({length:count},(_,index)=>({...project,id:`project-${index}`,name:`Project ${index}`}))
    render(<I18nProvider><IssueProjectPicker issue={makeIssue({project:undefined})} data={makeBootstrap({projects,teamSettings:{},projectTemplates:[],users:[],invitations:[],agentSkills:[]})} onUpdate={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('combobox',{name:'Add to project'}))
    const menu = screen.getByRole('dialog',{name:'Change Project'})
    const input = within(menu).getByRole('textbox')
    expect(input.parentElement?.classList.contains('is-visually-hidden')).toBe(count<=8)
    await user.type(input,'Project 0')
    expect(input.parentElement).not.toHaveClass('is-visually-hidden')
    expect(within(menu).getByRole('option',{name:'Project 0'})).toBeInTheDocument()
  })
})

async function preview(users: typeof viewer[]) {
  const modal = vi.spyOn(dialog, 'NewProjectDialog').mockReturnValue(<></>)
  onTestFinished(() => { modal.mockRestore() })
  const data = makeBootstrap({ users, projectTemplates: [], projects: [{ ...project, memberIds: ['gone', viewer.id] }] })
  render(<I18nProvider><IssueProjectPicker issue={makeIssue({ project: undefined })} data={data} onUpdate={vi.fn()}/></I18nProvider>)
  await userEvent.click(screen.getByRole('combobox', { name: 'Add to project' }))
  await userEvent.click(screen.getByRole('option', { name: 'Create new project…' }))
  return modal.mock.lastCall?.[0].dependencies?.[0].previewData
}
it('indexes picker preview members once', async () => {
  const users = [viewer], scans = vi.spyOn(users, 'find')
  await preview(users)
  expect(scans).not.toHaveBeenCalled()
})
it('shows the first renamed picker member after a removal', async () => {
  expect(await preview([{ ...viewer, displayName: 'Renamed' }, viewer])).toMatchObject({ member: 'Renamed', memberId: viewer.id })
})
