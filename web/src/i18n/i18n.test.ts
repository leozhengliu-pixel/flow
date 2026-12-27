import { describe, expect, it } from 'vitest'
import { translateToChinese } from './translate'

describe('translateToChinese', () => {
  it('translates exact strings and preserves surrounding whitespace', () => {
    expect(translateToChinese('Projects')).toBe('项目')
    expect(translateToChinese('  Projects  ')).toBe('  项目  ')
    expect(translateToChinese('123')).toBe('123')
  })

  it('translates dynamic counts and accessibility labels', () => {
    expect(translateToChinese('3 issues')).toBe('3 个事项')
    expect(translateToChinese('View {count} more').replace('{count}', '5')).toBe('再查看 5 项')
    expect(translateToChinese('2 of 5 projects completed. Click to view projects.')).toBe('已完成 2/5 个项目。点击查看项目。')
    expect(translateToChinese('1 project need an update. Click to open updates.')).toBe('1 个项目需要更新。点击打开更新。')
    expect(translateToChinese('Delete “Roadmap”?')).toBe('删除“Roadmap”吗？')
    expect(translateToChinese('Issues matching 2 filters')).toBe('事项符合 2 个筛选条件')
    expect(translateToChinese('All projects')).toBe('所有项目')
  })

  it('leaves business entity names untouched when no UI translation exists', () => {
    expect(translateToChinese('Acme Platform Migration')).toBe('Acme Platform Migration')
  })

  it('translates every fiscal month and nested settings option', () => {
    expect([
      'January', 'February', 'March', 'April', 'May', 'June',
      'July', 'August', 'September', 'October', 'November', 'December',
    ].map(translateToChinese)).toEqual([
      '一月', '二月', '三月', '四月', '五月', '六月',
      '七月', '八月', '九月', '十月', '十一月', '十二月',
    ])
    expect(translateToChinese('Squash and merge')).toBe('压缩合并')
    expect(translateToChinese('Pending invites')).toBe('待处理邀请')
    expect(translateToChinese('Suspended')).toBe('已停用')
    expect(translateToChinese('Exponential')).toBe('指数')
    expect(translateToChinese('Fibonacci')).toBe('斐波那契')
    expect(translateToChinese('Assign to issue creator')).toBe('分配给事项创建者')
    expect(translateToChinese('Assign to team owner')).toBe('分配给团队负责人')
    expect(translateToChinese('Use responsibility')).toBe('使用责任人规则')
  })
})

it.each([
  'This invitation is no longer pending. Refresh the list.',
  'Member status changed. Refresh the list.',
  'Provider type must be OIDC or SAML.',
  'Provider name is required.',
  'The issuer or metadata URL must use HTTPS without a username or password.',
  'OIDC requires a client ID.',
  'The client secret environment variable must start with FLOW_IDP_.',
  'Discovery domains need a dot. Remove spaces, @, / and colons.',
  'Default role must be owner, admin, member or guest.',
  'Mapped roles must be owner, admin, member or guest.',
  'The identity provider changed. Verify it again.',
  'Approved domains must include a dot.',
  'Team keys must be 2–5 letters (A–Z) or digits and start with a letter.',
])('translates the settings error "%s"', message => {
  expect(translateToChinese(message)).toMatch(/[一-龥]/)
})

it.each([
  'Authentication method required',
  'This workspace requires a second authentication factor.',
  'Sign in using a method allowed by your workspace administrator.',
  'Register passkey',
  'Verify with passkey',
  'Could not create sub-issue',
  'Could not upload attachment',
  'Change or add labels...',
  'Follow system',
  'The agent could not read the run instructions. Please try again.',
  'The agent could not start the run. Please try again.',
  'The agent no longer has access to this session.',
  'Import was interrupted. Please retry.',
  'Attempt limit reached after expired worker lease',
  'Personal chat postponement deadline reached.',
  'The tool was not executed because the run could not record the write.',
  'Invalid tool arguments: expected a complete JSON object. Send the call again with valid JSON arguments',
  'The session ended before the change was sent',
  'Could not confirm the current session',
  'Your workspace session has expired',
  'Workspace key is required',
  'Workspace access required',
  'workspace access denied',
  'workspace invitation required',
  'could not apply identity role',
  'could not grant workspace access',
  'authentication challenge belongs to another session',
  'authentication challenge expired',
  'invalid authentication challenge',
  'could not begin authentication',
  'could not check authentication challenge',
  'authentication origin changed',
  'invalid authentication response',
  'second factor verification failed',
  'passkey is no longer registered',
  'could not save authentication verification',
  'Personal account security requires an interactive session',
  'Authentication headers require an MCP connector',
  'Invalid authentication header',
  'Invalid header name',
  'Reserved protocol header',
  'Could not add connector',
  'This worker does not hold the run',
  "the run's prompt could not be read",
  "the run's application or requester no longer has access to the session",
  'The server could not confirm this change',
  'Workspace data changed during the read. Try again in a moment.',
  'Document checkpoint changed',
  'Full document snapshot required',
  'Document checkpoint is unavailable or invalid',
  'Document request body is larger than this server accepts',
  'secrets must be a list of {name, value}',
  'Set FLOW_CODING_SECRET_KEY to store environment secrets',
  'This repository already has an active environment',
  'review is unavailable',
  'Too many authentication headers',
  'Connector credential encryption is not configured',
  'Connector is not allowed',
  'Presence is temporarily unavailable',
  'Database is temporarily unavailable',
  'The workspace is temporarily unavailable',
  'The workspace is busy loading for other people; retry in a moment',
  'The workspace is busy saving other changes; your change was not saved, retry in a moment',
  'The server cannot take on this change right now; it was not saved',
  'this change conflicts with a change made at the same time; try again',
  'This create is still running or its result is unavailable. Retry with the same idempotency key.',
  'The create result is no longer accessible',
  'The server could not confirm this change. It may have been saved.',
  'Could not post project update',
  'Could not post initiative update',
  'Could not upload update attachment',
  'This item changed in another session',
  'Could not load issue',
  'Could not update issues',
  'Could not update selected issues',
  'Could not load issue history',
  'Issue read timed out',
  'Cannot read the selected issues',
  "You don't have access to this workspace",
  'Internal server error',
  'issueIds are required',
  'invalid input: issue parent would create a cycle',
  'Assignee is outside this workspace',
  'expectedVersions requires one positive version per selected issue',
  'batch updates are limited to 1000 issues',
  'issue statuses are inherited from the parent team',
  'configure a team-specific workflow before deleting this status',
  'invalid input: reserved status cannot be changed',
  'invalid input: issue statuses are inherited from the parent team',
  'invalid input: each workflow type needs at least one status',
  'Unauthorized',
  'Could not parse import',
  'Updating...',
  'Request failed: 503',
  'stateIds are required',
  'name and type are required',
  'Workspace read was superseded',
  'This project has already been restored',
  'This workspace feature is disabled',
  "You don't have permission to perform this action",
  'resource not found',
  'workspace not found',
  'Workspace not found',
  'invalid input',
  'invalid input: a customer has at most 50 domains and 50 external ids',
  'invalid pagination arguments: cursor was issued for different filters',
  'version conflict',
  'Failed to fetch',
  'Network request failed',
  'Not completed',
  'Could not read migration data',
  'Could not confirm saved mappings. Keep this result and check the destination before repeating any changes.',
  'could not read linked members',
  'Could not read review access',
  'Could not check running loops',
  'Could not load the triggering issue.',
  'The saved loop run state could not be read.',
  'The agent run failed.',
  'Part of the saved reply is missing. Please try again.',
  'Could not read worker runs',
  'Could not load saved harness state',
  'could not read the account',
  'invalid import file',
  'file is required',
  'could not parse import file',
  'imports are limited to 5000 rows',
  'import not found',
  'This change exceeds the configured transaction limit. Nothing was changed. An administrator can temporarily raise server.database.maxTransactionBytes for this change.',
  'Deletion not confirmed. Check the item before trying again.',
  'The previous document edit could not be confirmed. The save did not run.',
  'The previous document edit could not be confirmed. The restore did not run.',
  'The document edit could not be confirmed. The delete did not run.',
])('translates the server or session message "%s"', message => {
  expect(translateToChinese(message)).toMatch(/[一-龥]/)
})
