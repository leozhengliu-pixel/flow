import { beginSessionFlush, registerSessionEditor, clearSessionCaches, flushBeforeSessionEnd } from './session-cache-registry'
import { expect, it, vi } from 'vitest'
import { createSerialSave, enqueueDocumentWrite } from './serial-save'

function deferred() {
  let resolve!: () => void
  let reject!: (error: Error) => void
  const promise = new Promise<void>((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}

it('keeps one save in flight and makes flush wait for the newest queued edit', async () => {
  const save = createSerialSave()
  const first = deferred()
  const last = deferred()
  const processFirst = vi.fn(() => first.promise)
  const skip = vi.fn(async () => {})
  const processLast = vi.fn(() => last.promise)
  const pending = save(processFirst)
  await Promise.resolve()
  expect(processFirst).toHaveBeenCalledOnce()
  void save(skip)
  const flushed = save(processLast)
  expect(flushed).toBe(pending)
  expect(processLast).not.toHaveBeenCalled()
  first.resolve()
  await Promise.resolve()
  expect(skip).not.toHaveBeenCalled()
  expect(processLast).toHaveBeenCalledOnce()
  last.resolve()
  await flushed
})

it('runs the newest edit after an error and reports a terminal error to flush', async () => {
  const save = createSerialSave()
  const first = deferred()
  const retry = vi.fn(async () => {})
  const pending = save(() => first.promise)
  await Promise.resolve()
  void save(retry)
  first.reject(new Error('busy'))
  await pending
  expect(retry).toHaveBeenCalledOnce()
  await expect(save(async () => { throw new Error('offline') })).rejects.toThrow('offline')
  await save(retry)
  expect(retry).toHaveBeenCalledTimes(2)
})

it('serializes title and body writes for one document across editor mounts', async () => {
  const first = deferred()
  const body = vi.fn(async () => 'saved')
  const title = enqueueDocumentWrite('document-a', () => first.promise)
  const next = enqueueDocumentWrite('document-a', body)
  await expect(enqueueDocumentWrite('document-b', async () => 'other')).resolves.toBe('other')
  expect(body).not.toHaveBeenCalled()
  first.reject(new Error('busy'))
  await expect(title).rejects.toThrow('busy')
  await expect(next).resolves.toBe('saved')
})

it.each(['document', 'editor'])('stops waiting %s saves at session end', async kind => {
  const enqueue = kind === 'document' ? (run: () => Promise<void>) => enqueueDocumentWrite('d', run) : createSerialSave()
  const first = deferred()
  const started = deferred()
  const send = vi.fn(async () => {})
  const saving = enqueue(() => { started.resolve(); return first.promise }).catch(error => error)
  await started.promise
  const next = enqueue(send).catch(error => error)
  clearSessionCaches()
  first.resolve()
  await saving
  const result = await next
  expect(send).not.toHaveBeenCalled()
  expect(result).toMatchObject({ status: 401 })
})

it('waits for the document tail once through a workspace refresh before sign-out', async () => {
  vi.useFakeTimers()
  try {
    const first = deferred()
    const last = deferred()
    const body = vi.fn(() => last.promise)
    const title = enqueueDocumentWrite('d', () => first.promise)
    const saved = enqueueDocumentWrite('d', body)
    clearSessionCaches('u', 'team')
    const done = vi.fn()
    const flushed = flushBeforeSessionEnd().then(done)
    first.resolve()
    await vi.advanceTimersByTimeAsync(0)
    last.resolve()
    expect(done).not.toHaveBeenCalled()
    await Promise.all([flushed, title, saved])
    expect(body).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
})

it('reports a failed document save at sign-out', async () => {
  const edit = enqueueDocumentWrite('d', async () => { throw new TypeError('offline') })
  const saving = flushBeforeSessionEnd()
  await expect(edit).rejects.toThrow('offline')
  expect(await saving).toBe(false)
})

it('separates edits made during sign-out from the serial save being flushed', async () => {
  vi.useFakeTimers()
  const save = createSerialSave()
  const first = deferred()
  const next = vi.fn(async () => {})
  const unregister = registerSessionEditor(() => save(() => first.promise), () => {})
  const flush = beginSessionFlush()
  const done = vi.fn()
  void flush.saved.then(done)
  try {
    await Promise.resolve()
    const edit = save(next)
    first.resolve()
    await vi.advanceTimersByTimeAsync(0)
    expect(next).not.toHaveBeenCalled()
    expect(done).toHaveBeenCalledExactlyOnceWith(false)
    flush.release()
    await edit
    expect(next).toHaveBeenCalledOnce()
  } finally { unregister(); flush.release(); vi.useRealTimers() }
})
