import { expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { RelationPicker } from './relation-picker'

it('leaves out sub-issues that the viewer cannot edit and offers those with an inherited role', () => {
  const own = makeIssue({ id: 'own', title: 'Own issue' })
  const other = makeIssue({ id: 'other', title: 'Other issue', team: { ...own.team, id: 'other-team' }, creator: { ...own.creator!, id: 'somebody' } })
  const shared = { ...other, id: 'shared', title: 'Shared issue', permissions: [{ subjectType: 'workspace', subjectId: '', role: 'editor' }] }
  const below = { ...other, id: 'below', title: 'Issue below the shared one', parentId: 'shared' }
  const data = makeBootstrap({ issues: [own, other, shared, below], viewerRole: 'member' })
  data.teamMembers = [{ teamId: own.team.id, userId: data.viewer.id } as (typeof data.teamMembers)[number]]
  const picker = (type: 'parent_of' | 'related') => <RelationPicker open type={type} issueId="this" issues={data.issues} data={data} onOpenChange={vi.fn()} onSelect={vi.fn()}/>
  const view = render(picker('parent_of'))
  expect(screen.getByText('Own issue')).toBeInTheDocument()
  expect(screen.getByText('Issue below the shared one')).toBeInTheDocument()
  expect(screen.queryByText('Other issue')).not.toBeInTheDocument()
  view.rerender(picker('related'))
  expect(screen.getByText('Other issue')).toBeInTheDocument()
})
