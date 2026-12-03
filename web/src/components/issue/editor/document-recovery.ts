import { mergeUpdates } from 'yjs'
import { base64ToBytes, bytesToBase64 } from './editor-content'

export const maxDocumentRecoveryBytes = 8 * 1024 * 1024
const maxEntries = 4096
const journalPrefix = 'flow:document-outbox:'

interface RecoveryUpdate {
  scope: string
  id: string
  update: Uint8Array
  staged?: boolean
  journalIds?: string[]
}

interface RecoveryBudget {
  scope: string
  bytes: number
  entries: number
}

function waitForRequest<T>(request: IDBRequest<T>) {
  return new Promise<T>((resolve, reject) => {
    request.onsuccess = () => resolve(request.result)
    request.onerror = () => reject(request.error)
  })
}

let opening: Promise<IDBDatabase> | undefined

function recoveryDatabase() {
  opening ??= new Promise<IDBDatabase>((resolve, reject) => {
    const request = indexedDB.open('flow-document-recovery', 1)
    request.onupgradeneeded = () => {
      request.result.createObjectStore('updates', { keyPath: ['scope', 'id'] }).createIndex('scope', 'scope')
      request.result.createObjectStore('budgets', { keyPath: 'scope' })
    }
    request.onsuccess = () => {
      request.result.onversionchange = () => {
        request.result.close()
        opening = undefined
      }
      resolve(request.result)
    }
    request.onerror = () => reject(request.error)
    request.onblocked = () => reject(new Error('Document backup database is blocked'))
  }).catch(error => {
    opening = undefined
    throw error
  })
  return opening
}

export async function loadDocumentRecovery(scope: string): Promise<RecoveryUpdate[]> {
  const database = await recoveryDatabase()
  return waitForRequest(database.transaction('updates').objectStore('updates').index('scope').getAll(scope, maxEntries))
}

async function editDocumentRecovery(scope: string, edit: (updates: IDBObjectStore, budget: RecoveryBudget) => Promise<void>) {
  const database = await recoveryDatabase()
  const transaction = database.transaction(['updates', 'budgets'], 'readwrite', { durability: 'strict' })
  const complete = new Promise<void>((resolve, reject) => {
    transaction.oncomplete = () => resolve()
    transaction.onabort = () => reject(transaction.error ?? new Error('Document backup transaction aborted'))
  })
  const budgets = transaction.objectStore('budgets')
  try {
    const budget: RecoveryBudget = await waitForRequest(budgets.get(scope)) ?? { scope, bytes: 0, entries: 0 }
    await edit(transaction.objectStore('updates'), budget)
    if (budget.entries) {
      await waitForRequest(budgets.put(budget))
    } else {
      await waitForRequest(budgets.delete(scope))
    }
  } catch (error) {
    try { transaction.abort() } catch { /* The request may already have aborted the transaction. */ }
    await complete.catch(() => undefined)
    throw error
  }
  await complete
}

export function appendDocumentRecovery(scope: string, id: string, update: Uint8Array, staged?: boolean) {
  return editDocumentRecovery(scope, async (updates, budget) => {
    if (budget.bytes + update.byteLength > maxDocumentRecoveryBytes || budget.entries >= maxEntries) {
      throw new Error('Document backup size limit exceeded')
    }
    await waitForRequest(updates.add({ scope, id, update, staged } satisfies RecoveryUpdate))
    budget.bytes += update.byteLength
    budget.entries++
  })
}

function journalKey(scope: string, id = '') {
  return `${journalPrefix}${scope}:${id}`
}

export function stageDocumentRecovery(scope: string, id: string, update: Uint8Array) {
  // A hard reload can abandon an IndexedDB transaction waiting on JavaScript.
  // Keep each edit synchronously until a durable batch is acknowledged.
  if (update.byteLength <= maxDocumentRecoveryBytes) {
    try {
      localStorage.setItem(journalKey(scope, id), bytesToBase64(update))
      return Promise.resolve()
    } catch { /* Use the larger IndexedDB store when the journal is unavailable. */ }
  }
  return appendDocumentRecovery(scope, id, update, true)
}

function journalUpdates(scope: string, included: Set<string>) {
  const prefix = journalKey(scope)
  const entries: RecoveryUpdate[] = []
  for (const key of Object.keys(localStorage)) {
    if (!key.startsWith(prefix)) continue
    const id = key.slice(prefix.length)
    if (included.has(id)) continue
    const encoded = localStorage.getItem(key)
    if (encoded) entries.push({ scope, id, update: base64ToBytes(encoded), staged: true, journalIds: [id] })
  }
  return entries
}

// The transaction assigns journal entries to immutable batches. Another tab
// finds the same batch even if the first tab exited before it was sent.
export async function sealDocumentRecovery(scope: string, byteLimit: number) {
  const sealed: RecoveryUpdate[] = []
  await editDocumentRecovery(scope, async (updates, budget) => {
    const all: RecoveryUpdate[] = await waitForRequest(updates.index('scope').getAll(scope, maxEntries))
    const included = new Set(all.flatMap(entry => entry.journalIds ?? []))
    let journal: RecoveryUpdate[] = []
    try { journal = journalUpdates(scope, included) } catch { /* IndexedDB can still have pending entries. */ }
    let staged: RecoveryUpdate[] = []
    let bytes = 0
    const seal = async () => {
      if (!staged.length) return
      const update = staged.length === 1 ? staged[0].update : mergeUpdates(staged.map(entry => entry.update))
      // Merging may add a few bytes of CRDT encoding overhead.
      const batch: RecoveryUpdate[] = staged.length > 1 && update.byteLength <= byteLimit
        ? [{ scope, id: `collab_${crypto.randomUUID()}`, update, journalIds: staged.flatMap(entry => entry.journalIds ?? []) }]
        : staged.map(({ scope, id, update, journalIds }) => ({ scope, id, update, journalIds }))
      const stored = staged.filter(entry => !entry.journalIds)
      budget.bytes += batch.reduce((sum, entry) => sum + entry.update.byteLength, 0) - stored.reduce((sum, entry) => sum + entry.update.byteLength, 0)
      budget.entries += batch.length - stored.length
      if (budget.bytes > maxDocumentRecoveryBytes || budget.entries > maxEntries) throw new Error('Document backup size limit exceeded')
      for (const entry of stored) await waitForRequest(updates.delete([scope, entry.id]))
      for (const entry of batch) await waitForRequest(updates.add(entry))
      sealed.push(...batch)
      staged = []
      bytes = 0
    }
    for (const entry of [...all, ...journal]) {
      if (!entry.staged) {
        sealed.push(entry)
        continue
      }
      if (bytes + entry.update.byteLength > byteLimit) await seal()
      staged.push(entry)
      bytes += entry.update.byteLength
    }
    await seal()
  })
  return sealed
}

export function clearDocumentRecovery(scope: string, ids: string[]) {
  if (!ids.length) return Promise.resolve()
  return editDocumentRecovery(scope, async (updates, budget) => {
    for (const id of ids) {
      const key = [scope, id]
      const stored: RecoveryUpdate | undefined = await waitForRequest(updates.get(key))
      if (!stored) continue
      for (const journalId of stored.journalIds ?? []) localStorage.removeItem(journalKey(scope, journalId))
      await waitForRequest(updates.delete(key))
      budget.bytes -= stored.update.byteLength
      budget.entries--
    }
  })
}
