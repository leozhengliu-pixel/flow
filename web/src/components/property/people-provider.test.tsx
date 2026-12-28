import { render, screen } from '@testing-library/react'
import { expect, it } from 'vitest'

import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import { usePeopleDirectory } from './people-context'
import { PeopleProvider } from './people-provider'

it('updates online users without reading project or document membership again', () => {
  const reads = { projects: 0, documents: 0 }
  const { users, teams } = makeBootstrap()
  const projects = [{ ...project, get teamIds() { reads.projects++; return [teams[0].id] } }]
  const documents = [{
    id: 'doc', slugId: 'doc', title: 'Plan', content: '', creator: viewer, teamIds: [], favorite: false,
    subscriberIds: [], revisions: [], createdAt: '', updatedAt: '',
    get projectIds() { reads.documents++; return [project.id] },
  }]
  function Counts() {
    const { onlineUserIds, teamDirectory } = usePeopleDirectory()
    const team = teamDirectory.get(teams[0].id)!
    return <output>{[...(onlineUserIds ?? [])].join(',')} {team.projectCount} {team.documentCount}</output>
  }
  const directory = (user: typeof viewer) => <PeopleProvider users={users} teams={teams} projects={projects} documents={documents} presence={[{ user, clientId: 'client', lastSeenAt: '' }]}><Counts/></PeopleProvider>
  const { rerender } = render(directory(viewer))
  expect(screen.getByRole('status')).toHaveTextContent(`${viewer.id} 1 1`)
  reads.projects = reads.documents = 0
  rerender(directory(teammate))
  expect(screen.getByRole('status')).toHaveTextContent(`${teammate.id} 1 1`)
  expect(reads).toEqual({ projects: 0, documents: 0 })
})
