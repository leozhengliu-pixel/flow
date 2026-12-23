import { describe, expect, it } from 'vitest'

import { canEditInitiatives } from './initiative-permission'
import { makeBootstrap } from '@/test/fixtures'

describe('canEditInitiatives', () => {
  it.each([
    ['member', undefined, true], ['guest', undefined, false], ['admin', undefined, true],
    ['member', 'members', true], ['guest', 'members', false],
    ['member', 'admins', false], ['admin', 'admins', true], ['owner', 'admins', true],
    ['admin', 'owners', false], ['owner', 'owners', true],
  ] as const)('%s with %s: %s', (viewerRole, initiativePermission, allowed) => {
    const data = makeBootstrap()
    expect(canEditInitiatives({ viewerRole, workspaceSettings: { ...data.workspaceSettings, initiativePermission } })).toBe(allowed)
  })
})
