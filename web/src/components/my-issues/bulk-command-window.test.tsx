import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { VirtuosoMockContext } from 'react-virtuoso'
import { beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { loadChineseDictionary } from '@/i18n/translate'
import { simulateMenuExit } from '@/test/menu-exit'
import { MyIssuesBulkActionBar, type MyIssuesBulkAction, type MyIssuesBulkActionOption } from './my-issues-bulk-action-bar'
import type { MyIssuesRowData } from './my-issues-list'

const invite = vi.hoisted(() => vi.fn())
vi.mock('@/lib/invite-navigation', () => ({ openMemberInvite: invite, viewerCanInvite: () => true }))
class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })
Object.defineProperty(Element.prototype, 'scrollTo', { configurable: true, value: () => {} })
const choices = Array.from({ length: 120 }, (_, i) => ({ id: 'id-' + i, label: 'Choice ' + i }))
const issues = [{ id: 'issue', identifier: 'A-1', title: 'One', labels: [] }] as unknown as MyIssuesRowData[]
beforeEach(() => { localStorage.setItem('flow:locale', 'en-US'); invite.mockClear() })

async function open(action: MyIssuesBulkAction, options: MyIssuesBulkActionOption[] = choices) {
  const user = userEvent.setup()
  const edit = vi.fn()
  render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 368, itemHeight: 46 }}>
    <MyIssuesBulkActionBar selectedIssues={issues} actionOptions={id => id === action ? options : undefined} onAction={edit} onClear={vi.fn()}/>
  </VirtuosoMockContext.Provider></I18nProvider>)
  await user.click(document.querySelector<HTMLButtonElement>('[data-my-issues-bulk-bar] [aria-expanded]')!)
  const name = action === 'assign' ? 'Assign to...' : action === 'labels' ? 'Change or add labels...' : 'Add to project...'
  await user.click(document.querySelector<HTMLElement>('[cmdk-item][data-value="' + name + '"]')!)
  return { user, edit }
}

it.each(['assign', 'labels', 'project'] as const)('mounts a bounded first frame and retains the closing %s rows', async action => {
  const styles = simulateMenuExit('dialog')
  try {
    const { user, edit } = await open(action)
    const first = screen.getByText('Choice 0')
    expect(document.querySelectorAll('[cmdk-item]').length).toBeLessThan(25)
    expect(screen.queryByText('Choice 119')).toBeNull()
    expect(document.querySelector('[cmdk-item][aria-selected=true]')).toBeNull()
    await user.click(first)
    expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-0')
    expect(first.closest('[data-state=closed]')).toHaveAttribute('inert')
  } finally { styles.mockRestore() }
})

it('leaves a 79-option list intact', async () => {
  const { user } = await open('project', choices.slice(0, 79))
  expect(document.querySelectorAll('[cmdk-item]')).toHaveLength(79)
  await user.keyboard('{End}{Enter}')
  expect(screen.queryByRole('dialog')).toBeNull()
})

it('recovers from an empty search and chooses a result beyond the first screen', async () => {
  const { user, edit } = await open('project', choices.slice(0, 80))
  expect(document.querySelectorAll('[cmdk-item]').length).toBeLessThan(25)
  await user.keyboard('{End}zzz')
  expect(screen.getByText('No commands found')).toBeVisible()
  await user.clear(screen.getByRole('combobox'))
  await user.keyboard('Choice 77{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith('project', issues, 'id-77')
})

it('traverses the whole list and wraps without selecting a heading', async () => {
  const { user, edit } = await open('assign')
  await user.keyboard('{End}{Home}{ArrowDown}{ArrowUp}{ArrowUp}{ArrowUp}{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith('assign', issues, 'id-119')
})

it('reaches Invite and assign after the last person', async () => {
  const { user, edit } = await open('assign')
  await user.keyboard('{End}{Enter}')
  expect(invite).toHaveBeenCalledOnce()
  expect(edit).not.toHaveBeenCalled()
})

it('matches the translated invite command after the last person', async () => {
  await loadChineseDictionary()
  localStorage.setItem('flow:locale', 'zh-CN')
  const { user, edit } = await open('assign')
  await user.keyboard('邀请并指派{Enter}')
  expect(invite).toHaveBeenCalledOnce()
  expect(edit).not.toHaveBeenCalled()
})

it('searches translated project keywords outside the initial window', async () => {
  await loadChineseDictionary()
  localStorage.setItem('flow:locale', 'zh-CN')
  const { user, edit } = await open('project', [...choices, { id: 'last', label: 'No project' }])
  await user.keyboard('无项目{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith('project', issues, 'last')
})

const grouped = choices.map(option => ({ ...option, groupId: 'kind', groupLabel: 'Kind' }))
it('searches across group headings and opens a large label group', async () => {
  const { user, edit } = await open('labels', [{ id: 'team', label: 'Local', scope: 'team' }, ...grouped, { id: 'w', label: 'Shared' }])
  expect(screen.getByText('Team labels')).toBeVisible()
  expect(screen.getByText('Workspace labels')).toBeVisible()
  await user.click(screen.getByText('Kind'))
  expect(document.querySelectorAll('[cmdk-item]').length).toBeLessThan(25)
  await user.keyboard('{End}{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith('labels', issues, 'id-119')
})

it('reaches grouped labels directly through path search', async () => {
  const { user, edit } = await open('labels', grouped)
  await user.keyboard('119{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith('labels', issues, 'id-119')
})
