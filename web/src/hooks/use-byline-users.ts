import { useLayoutEffect, useMemo, useState } from 'react'
import type { User } from '@/types/flow'
import { liveActorUser } from '@/lib/actor-attribution'

function sameProfile(a?: User, b?: User) {
  return a === b || (a?.id === b?.id && a?.name === b?.name && a?.displayName === b?.displayName &&
    a?.avatarUrl === b?.avatarUrl && a?.deleted === b?.deleted && a?.app === b?.app)
}

type Byline = { written: User; member?: User; author: User }

// A changed record can arrive before the directory catches up. Keep its newer
// byline until that member changes, even across unrelated directory refreshes.
export function useBylineUsers<T extends { id: string }>(rows: T[], users: User[] | undefined, read: (row: T) => User) {
  const directory = useMemo(() => new Map(users?.map(user => [user.id, user])), [users])
  const resolve = (previous?: Map<string, Byline>) => {
    const entries = new Map(rows.map((row): [string, Byline] => {
      const written = read(row), member = directory.get(written?.id), old = previous?.get(row.id)
      const newer = old && old.written?.id === written?.id && sameProfile(member, old.member) &&
        (!sameProfile(written, old.written) || sameProfile(old.author, written))
      const erased = old?.author?.deleted && old.author.id === written?.id ? old.author : undefined
      const useMember = member?.deleted || (member?.name && !member.app && !written?.app && !newer)
      const author = erased ?? liveActorUser(useMember && !written?.deleted ? member : written)
      return [row.id, { written, member, author: old && sameProfile(author, old.author) ? old.author : author }]
    }))
    return { rows, directory, entries }
  }
  const [cache] = useState(() => {
    let committed: ReturnType<typeof resolve> | undefined
    return { read: () => committed, commit: (next: ReturnType<typeof resolve>) => { committed = next } }
  })
  const previous = cache.read()
  const seen = previous?.rows === rows && previous.directory === directory ? previous : resolve(previous?.entries)
  useLayoutEffect(() => cache.commit(seen), [cache, seen])
  return (row: T) => seen.entries.get(row.id)?.author ?? read(row)
}
