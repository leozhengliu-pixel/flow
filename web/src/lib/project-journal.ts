import type { ProjectMutationInput } from '@/components/projects-page/projects-page'
import type { BootstrapData, Project } from '@/types/flow'
import { isOlderTimestamp } from './updated-at'
import { registerSessionCacheClearer } from './session-cache-registry'

const header = 'X-Flow-Journal-Head'
type Position = { tag: string; head: bigint }
type Scope = {
  workspace: Pick<BootstrapData['workspace'], 'id' | 'urlKey'>
  viewer: Pick<BootstrapData['viewer'], 'id'>
}
type Write = { summary: string; request: number; delivered: number; position?: Position; pending?: Position; shown?: Position }
type Journal = {
  generation: number
  viewer?: string
  workspace?: string
  delivered: number
  retiredThrough: number
  otherThrough: number
  turn: number
  writes: Map<string, Write>
  otherEdits: Map<string, number>
}
// A proof can still be needed by a parsed read or a delayed edit after
// React commits. Keep a bounded history and retire older requests with it.
const workspaceLimit = 16
const projectLimit = 256
const journals = new Map<string, Journal>()
let sequence = 0

// The token is opaque and local to one workspace/viewer/generation. Never
// install it as a replay cursor or convert a 64-bit head to a JS number.
function position(value?: string | null): Position | undefined {
  if (!value || value.length > 63) return
  const match = /^([\w-]{43})\.([1-9]\d{0,18})$/.exec(value)
  if (!match || match[0] !== value) return
  const head = BigInt(match[2])
  if (head <= 9223372036854775807n) return { tag: match[1], head }
}

registerSessionCacheClearer((_viewer, key) => {
  if (key) journals.delete(key)
  else journals.clear()
})

function trimHistory(state: Journal) {
  if (state.writes.size > projectLimit) {
    // Prefer acknowledged rows. A deleted row or an obsolete epoch can
    // leave a pending proof that no future bootstrap can acknowledge.
    let oldest = state.writes.keys().next().value!
    for (const [id, write] of state.writes) {
      if (!write.pending && write.delivered < state.delivered) {
        oldest = id
        break
      }
    }
    state.retiredThrough = Math.max(state.retiredThrough, state.writes.get(oldest)!.delivered)
    state.writes.delete(oldest)
  }
  if (state.otherEdits.size > projectLimit) {
    const oldest = state.otherEdits.keys().next().value!
    state.otherThrough = state.otherEdits.get(oldest)!
    state.otherEdits.delete(oldest)
  }
}

function journal(key: string): Journal {
  let state = journals.get(key)
  if (!state) {
    state = { generation: ++sequence, delivered: 0, retiredThrough: 0, otherThrough: 0, turn: 0, writes: new Map(), otherEdits: new Map() }
    if (journals.size >= workspaceLimit) journals.delete(journals.keys().next().value!)
  } else {
    journals.delete(key)
  }
  journals.set(key, state)
  return state
}

function matches(state: Journal, scope?: Scope | null) {
  return !!scope?.workspace?.id && !!scope.viewer?.id && state.viewer === scope.viewer.id && state.workspace === scope.workspace.id &&
    journals.get(scope.workspace.urlKey) === state
}

function covers(proof?: Position, floor?: Position) {
  return !!proof && !!floor && proof.tag === floor.tag && proof.head >= floor.head
}

// A read can be parsed but never rendered. Mark only a row actually taken
// from that read. Object spread preserves the marker during body hydration,
// while JSON and the persistent store never see it.
const proofKey = Symbol('project snapshot')
type Stamped = Project & { [proofKey]?: { generation: number; id: string; summary: string; proof: Position } }
function snapshot(state: Journal, row?: Stamped) {
  const mark = row?.[proofKey]
  if (row && mark && mark.generation === state.generation && mark.id === row.id && mark.summary === row.summary) return mark.proof
}

// Run after React commits. Replaying or discarding a reducer is side-effect free.
export function confirmProjectReads(data: Scope & Pick<BootstrapData, 'projects' | 'issueCollectionPaged' | 'sync'> | null) {
  if (!data?.issueCollectionPaged || data.sync) return
  const state = journals.get(data.workspace.urlKey)
  if (!state || !state.writes.size || !matches(state, data)) return
  for (const row of data.projects) {
    const proof = snapshot(state, row)
    if (!proof) continue
    const write = state.writes.get(row.id)
    if (!write || !covers(proof, write.position ?? write.pending) || covers(write.shown, proof)) continue
    write.summary = row.summary
    write.shown = proof
    write.delivered = ++state.delivered
    if (covers(proof, write.pending)) write.pending = undefined
  }
}

export function beginProjectEdit(scope: Scope, id: string, input: ProjectMutationInput) {
  const key = scope.workspace.urlKey
  let state = journal(key)
  if (state.viewer && !matches(state, scope)) {
    journals.delete(key)
    state = journal(key)
  }
  state.viewer = scope.viewer.id
  state.workspace = scope.workspace.id
  const request = ++sequence
  const started = state.delivered
  const summaryOnly = typeof input.summary === 'string' &&
    Object.entries(input).every(([field, value]) => field === 'summary' || value === undefined)
  const headers: Record<string, string> = { 'X-Workspace-Key': key }
  if (summaryOnly) headers[header] = 'request'
  let receipt: Position | undefined
  let accepted: Write | undefined
  let completed = false
  return {
    headers,
    observe(response: Response) {
      receipt = response.ok && summaryOnly ? position(response.headers?.get(header)) : undefined
    },
    // Called after JSON parsing. An unrelated project's higher head says
    // nothing about whether this project's response can still be applied.
    complete(project: Project) {
      if (project?.id !== id || journals.get(key) !== state || summaryOnly && typeof project.summary !== 'string') return
      completed = true
      if (!summaryOnly) {
        state.otherEdits.delete(id)
        state.otherEdits.set(id, ++state.delivered)
        trimHistory(state)
      }
      if (typeof input.summary !== 'string' || typeof project.summary !== 'string') return
      const prior = state.writes.get(id)
      if (!prior && started < state.retiredThrough) return
      if (prior) {
        const previous = prior.position ?? prior.pending
        if (covers(prior.shown, receipt) || covers(previous, receipt)) return
        if ((!receipt || !prior.position || receipt.tag !== prior.position.tag) && request < prior.request) return
      }
      accepted = {
        summary: project.summary,
        request: Math.max(request, prior?.request ?? 0),
        delivered: ++state.delivered,
        position: receipt,
        shown: prior?.shown,
        pending: receipt ?? prior?.pending,
      }
      state.writes.delete(id)
      state.writes.set(id, accepted)
      trimHistory(state)
    },
    active(scope: Scope | null) {
      return matches(state, scope)
    },
    current(scope: Scope | null) {
      return completed && matches(state, scope) && (!summaryOnly || !!accepted && state.writes.get(id) === accepted && !covers(accepted.shown, receipt))
    },
    // PATCH returns the whole row. Preserve concurrent changes to fields
    // outside the summary edit, irrespective of which response arrived first.
    merge(current: Project, incoming: Project) {
      if (isOlderTimestamp(incoming.updatedAt, current.updatedAt)) return current
      // The read and PATCH may be queued in the very same React batch.
      if (summaryOnly && covers(snapshot(state, current), receipt)) return current
      if (summaryOnly && (state.otherEdits.get(id) ?? state.otherThrough) > started) {
        const { [proofKey]: _, ...rest } = current as Stamped
        return { ...rest, summary: incoming.summary }
      }
      if (!summaryOnly && typeof incoming.summary === 'string' && isOlderTimestamp(current.updatedAt, incoming.updatedAt)) return incoming
      const latest = state.writes.get(id)
      if (typeof incoming.summary !== 'string' || !summaryOnly && (latest ? latest !== accepted && latest.delivered > started : state.retiredThrough > started)) {
        const next: Stamped = { ...incoming, summary: current.summary }
        if (snapshot(state, current)) next[proofKey] = (current as Stamped)[proofKey]
        return next
      }
      return incoming
    },
  }
}

type Read = { directoryOverlays?: WeakSet<Project[]>; state: Journal; started: number; proof?: Position }
const reads = new WeakMap<Project[], Read>()

// Removing document links changes resources but keeps the same project read.
export function retainProjectRead(source: Project[], projects: Project[]) {
  const read = reads.get(source)
  if (read) reads.set(projects, read)
  return projects
}

export function beginProjectRead(key: string, headers?: Record<string, string>) {
  const state = journal(key)
  const started = state.delivered
  let overlaid: WeakSet<Project[]> | undefined
  let floor: Position | undefined
  if (headers) {
    const floors = new Map<string, Position>()
    for (const { pending } of state.writes.values()) {
      if (pending && pending.head > (floors.get(pending.tag)?.head ?? 0n)) floors.set(pending.tag, pending)
    }
    // A removed row or old epoch may never be acknowledged. Share the
    // existing requests across tags without scheduling any extra fetch.
    if (floors.size) {
      floor = [...floors.values()][state.turn++ % floors.size]
      headers[header] = floor.tag + '.' + floor.head
    }
  }
  let proof: Position | undefined
  return {
    observe(response: Response) {
      const ack = floor && response.ok ? position(response.headers?.get(header)) : undefined
      proof = ack && floor && ack.tag === floor.tag && ack.head >= floor.head ? ack : undefined
    },
    record(data: BootstrapData) {
      if (!Array.isArray(data.projects) || !data.issueCollectionPaged || data.workspace?.urlKey !== key) return data
      reads.set(data.projects, { state, started, proof: matches(state, data) ? proof : undefined })
      return data
    },
    active() {
      return journals.get(key) === state && started >= state.retiredThrough
    },
    directory(rows: Project[]) {
      overlaid ??= new WeakSet()
      reads.set(rows, { state, started, directoryOverlays: overlaid })
      return rows
    },
    // Only a committed merge counts. React may replay or discard the updater.
    replacedSummary(rows: Project[]) {
      return overlaid?.has(rows) ?? false
    },
  }
}

export function retiredProjectRead(data: BootstrapData) {
  const read = reads.get(data.projects)
  return !!read && (journals.get(data.workspace.urlKey) !== read.state || read.started < read.state.retiredThrough)
}

// Recheck at the state update, not at fetch completion. A body may already
// have parsed when the edit succeeds. Only the incoming rows grant visibility.
export function mergeProjectSummaries(scope: Scope, current: Project[], incoming: Project[]): Project[] {
  const read = reads.get(incoming)
  if (!read || !matches(read.state, scope) || !read.state.writes.size) return incoming
  if (read.started < read.state.retiredThrough) return current
  let held: Map<string, Project> | undefined
  let merged: Project[] | undefined
  for (let i = 0; i < incoming.length; i++) {
    const row = incoming[i]
    const write = read.state.writes.get(row.id)
    if (!write) continue
    if (!held) {
      held = new Map()
      for (const item of current) if (read.state.writes.has(item.id)) held.set(item.id, item)
    }
    const prior = held.get(row.id)
    const proof = read.proof
    const earlier = snapshot(read.state, prior) ?? write.shown
    const stale = proof && earlier && earlier.tag === proof.tag && earlier.head > proof.head
    const covered = proof && covers(proof, write.position ?? write.pending)
    let next: Stamped
    // With the project-list projection the directory and the edited row
    // live in separate lists. Its prior row can still predate the save.
    if (read.directoryOverlays && write.delivered > read.started) {
      if (row.summary === write.summary) continue
      merged ??= incoming.slice()
      if (typeof row.summary === 'string') read.directoryOverlays.add(merged)
      next = { ...row, summary: write.summary }
    } else if (typeof row.summary !== 'string' || stale ||
        write.delivered > read.started && !(write.position && covered)) {
      if (!prior || typeof prior.summary !== 'string') continue
      next = { ...row, summary: prior.summary }
      const mark = (prior as Stamped)[proofKey]
      if (mark && snapshot(read.state, prior)) next[proofKey] = mark
    } else if (proof && covered) {
      next = { ...row, [proofKey]: { generation: read.state.generation, id: row.id, summary: row.summary, proof } }
    } else continue
    merged ??= incoming.slice()
    merged[i] = next
  }
  return merged ?? incoming
}
