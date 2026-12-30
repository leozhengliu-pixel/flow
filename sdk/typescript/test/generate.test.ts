import { execFileSync } from 'node:child_process'
import { describe, expect, it } from 'vitest'
import { operations } from '../src/generated/index.js'

describe('generated code', () => {
  it('is up to date with docs/openapi.json', () => {
    const output = execFileSync(process.execPath, [new URL('../scripts/generate.mjs', import.meta.url).pathname, '--check'], { encoding: 'utf8' })
    expect(output).toContain('up to date')
  })

  it('keeps internal settings routes with documented errors out of the SDK', () => {
    expect(operations).not.toHaveProperty('putApplicationPolicies')
    expect(operations).not.toHaveProperty('postIdentityProvidersIdVerify')
  })

  it('keeps Inbox pagination internal when the unread count is optional', () => {
    expect(operations).not.toHaveProperty('getNotifications')
  })

  it('covers the typed operations the client relies on', () => {
    for (const name of ['getViewer', 'getIssueRecords', 'postIssues', 'putCustomers', 'postIssuesIdLinkAttachments', 'postFiles', 'getFilesSign'] as const) {
      expect(operations[name]).toBeDefined()
    }
    expect(operations.putCustomers.successStatuses).toEqual([200, 201])
  })
})
