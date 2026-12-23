import { expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { RelationPicker } from './relation-picker'

it('offers only issues that the viewer can edit as sub-issues', () => {
  const own = makeIssue({ id: 'own', title: 'Own issue' })
  const other = makeIssue({ id: 'other', title: 'Other issue', team: { ...own.team, id: 'other-team' }, creator: { ...own.creator!, id: 'somebody' } })
  const data = makeBootstrap({ issues: [own, other], viewerRole: 'member' })
  data.teamMembers = [{ teamId: own.team.id, userId: data.viewer.id } as (typeof data.teamMembers)[number]]
  const picker = (type: 'parent_of' | 'related') => <RelationPicker open type={type} issueId="this" issues={data.issues} data={data} onOpenChange={vi.fn()} onSelect={vi.fn()}/>
  const view = render(picker('parent_of'))
  expect(screen.getByText('Own issue')).toBeInTheDocument()
  expect(screen.queryByText('Other issue')).not.toBeInTheDocument()
  view.rerender(picker('related'))
  expect(screen.getByText('Other issue')).toBeInTheDocument()
})
