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
