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
