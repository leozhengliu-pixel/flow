export const maxDocumentRecoveryBytes = 8 * 1024 * 1024
const maxEntries = 4096

interface RecoveryUpdate {
  scope: string
  id: string
  update: Uint8Array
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

export function appendDocumentRecovery(scope: string, id: string, update: Uint8Array) {
  return editDocumentRecovery(scope, async (updates, budget) => {
    if (budget.bytes + update.byteLength > maxDocumentRecoveryBytes || budget.entries >= maxEntries) {
      throw new Error('Document backup size limit exceeded')
    }
    await waitForRequest(updates.add({ scope, id, update } satisfies RecoveryUpdate))
    budget.bytes += update.byteLength
    budget.entries++
  })
}

export function clearDocumentRecovery(scope: string, ids: string[]) {
  if (!ids.length) return Promise.resolve()
  return editDocumentRecovery(scope, async (updates, budget) => {
    for (const id of ids) {
      const key = [scope, id]
      const stored: RecoveryUpdate | undefined = await waitForRequest(updates.get(key))
      if (!stored) continue
      await waitForRequest(updates.delete(key))
      budget.bytes -= stored.update.byteLength
      budget.entries--
    }
  })
}
