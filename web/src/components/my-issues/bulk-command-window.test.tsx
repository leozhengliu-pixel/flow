import { fireEvent, render, screen } from '@testing-library/react'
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
const selectedLabel = { id: choices[0].id, name: choices[0].label, color: '#336699' }
const issues = [{ id: 'issue', identifier: 'A-1', title: 'One', labels: [] }] as unknown as MyIssuesRowData[]
beforeEach(() => { localStorage.setItem('flow:locale', 'en-US'); invite.mockClear() })

async function open(action: MyIssuesBulkAction, options: MyIssuesBulkActionOption[] = choices, search = false, selected = issues) {
  const user = userEvent.setup()
  const edit = vi.fn()
  const menu = (options: MyIssuesBulkActionOption[]) => <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 368, itemHeight: 46 }}>
    <MyIssuesBulkActionBar selectedIssues={selected} actionOptions={id => id === action ? options : undefined} onAction={edit} onClear={vi.fn()}/>
  </VirtuosoMockContext.Provider></I18nProvider>
  const { rerender } = render(menu(options))
  await user.click(document.querySelector<HTMLButtonElement>('[data-my-issues-bulk-bar] [aria-expanded]')!)
  const name = action === 'status' ? 'Change status...' : action === 'assign' ? 'Assign to...' : action === 'labels' ? 'Change or add labels...' : 'Add to project...'
  if (search) await user.keyboard(name.slice(0, -3))
  await user.click(document.querySelector<HTMLElement>('[cmdk-item][data-value="' + name + '"]')!)
  return { user, edit, update: (next: MyIssuesBulkActionOption[]) => rerender(menu(next)) }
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

for (const action of ['labels', 'assign', 'project'] as const) {
  it(`matches the unfiltered ${action} command on open, hover, clear and composition`, async () => {
    const { user, edit } = await open(action)
    const input = screen.getByRole('combobox')
    const marked = () => document.querySelector('[cmdk-item][aria-selected=true]')
    expect(marked()).toBeNull()
    await user.keyboard('{Enter}')
    expect(edit).not.toHaveBeenCalled()
    await user.keyboard('{ArrowDown}')
    expect(marked()).toContainElement(screen.getByText('Choice 0'))
    fireEvent.keyDown(input, { key: 'Enter', isComposing: true })
    fireEvent.keyDown(input, { key: 'Enter', keyCode: 229, isComposing: true })
    expect(edit).not.toHaveBeenCalled()
    await user.keyboard('{ArrowDown}')
    expect(marked()).toContainElement(screen.getByText('Choice 1'))
    await user.hover(screen.getByText('Choice 3'))
    expect(marked()).toContainElement(screen.getByText('Choice 3'))
    await user.keyboard('{ArrowDown}')
    expect(marked()).toContainElement(screen.getByText('Choice 4'))
    await user.keyboard('zzz')
    expect(marked()).toBeNull()
    await user.clear(input)
    expect(marked()).toContainElement(screen.getByText('Choice 0'))
    await user.keyboard('{End}{Home}{Enter}')
    expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-0')
  })

  it(`wraps ArrowUp at the top of the ${action} command`, async () => {
    const { user, edit } = await open(action)
    await user.keyboard('{Home}{ArrowUp}{Enter}')
    if (action === 'assign') expect(invite).toHaveBeenCalledOnce()
    else expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-119')
  })

  it(`matches the ${action} command opened from a filtered action list`, async () => {
    const { user, edit } = await open(action, choices, true)
    if (action === 'labels') {
      expect(document.querySelector('[cmdk-item][aria-selected=true]')).toContainElement(screen.getByText('Choice 0'))
      await user.keyboard('{Enter}')
      expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-0')
    } else {
      expect(screen.getByRole('combobox')).toHaveValue(action === 'assign' ? 'Assign to' : 'Add to project')
      await user.clear(screen.getByRole('combobox'))
      await user.keyboard('{ArrowDown}{Enter}')
      expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-1')
    }
  })
}

it.each(['assign', 'project', 'labels'] as const)('keeps the first restored %s row marked when clearing a match', async action => {
  const { user, edit } = await open(action)
  const input = screen.getByRole('combobox')
  fireEvent.change(input, { target: { value: 'Choice 117' } })
  expect(document.querySelector('[cmdk-item][aria-selected=true]')).toContainElement(screen.getByText('Choice 117'))
  await user.clear(input)
  // The invite group follows the two restored people. In the other menus the
  // highest ranked match (117) follows restored choices 108 through 116.
  const first = action === 'assign' ? 118 : 108
  expect(document.querySelector('[cmdk-item][aria-selected=true]')).toContainElement(screen.getByText('Choice ' + first))
  await user.keyboard('{ArrowDown}{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-' + (first + 1))
})

for (const size of [30, 200]) {
  for (const action of ['labels', 'project', 'assign', 'status'] as const) {
    it(`keeps the explicit ${action} choice by ID through live edits at ${size}`, async () => {
      const selected = [{ ...issues[0], labels: [selectedLabel] }]
      const rows = Array.from({ length: size }, (_, i) => ({ id: 'id-' + i, label: 'Example ' + i }))
      if (action === 'assign' || action === 'project') rows.unshift({ id: '', label: action === 'assign' ? 'No assignee' : 'No project' })
      const { user, edit, update } = await open(action, rows, false, selected)
      await user.hover(screen.getByText('Example 2'))
      const renamed = [{ id: 'new', label: 'Added' }, ...rows.map(item => item.id === 'id-2' ? { ...item, label: 'Renamed' } : item)]
      update(renamed)
      expect(screen.getByText('Renamed').closest('[cmdk-item]')).toHaveAttribute('aria-selected', 'true')
      update(rows.filter(item => item.id !== 'id-2'))
      await user.keyboard('{Enter}')
      expect(edit).not.toHaveBeenCalled()
      expect(document.querySelector('[cmdk-item][aria-selected=true]')).toBeNull()
    })
  }
  it.each(['labels', 'project', 'assign'] as const)(`does not default to clearing %s at ${size}`, async action => {
    const options = Array.from({ length: size }, (_, i) => ({ id: 'id-' + i, label: 'Example ' + i }))
    if (action !== 'labels') options.unshift({ id: '', label: action === 'assign' ? 'No assignee' : 'No project' })
    const { user, edit } = await open(action, options, false, [{ ...issues[0], labels: [selectedLabel] }])
    await user.type(screen.getByRole('combobox'), action === 'labels' ? 'remove all' : 'no ')
    await user.keyboard('{Enter}')
    expect(edit).not.toHaveBeenCalled()
    await user.keyboard('{Home}{Enter}')
    expect(edit).toHaveBeenCalledOnce()
  })
}

it.each(['labels', 'assign', 'project', 'status'] as const)('retains %s search and focus across 79 and 80 choices', async action => {
  const { user, update } = await open(action, choices.slice(0, 79))
  const input = screen.getByRole('combobox')
  await user.type(input, 'Choice')
  for (const size of [80, 79]) {
    update(choices.slice(0, size))
    expect(input).toHaveFocus()
    expect(input).toHaveValue('Choice')
  }
})

it.each(['labels', 'project', 'assign', 'status'] as const)('keeps the first %s search match by ID on insertion', async action => {
  const { user, edit, update } = await open(action, choices.slice(0, 79))
  await user.type(screen.getByRole('combobox'), 'Choice')
  const marked = document.querySelector('[cmdk-item][aria-selected=true]')
  expect(marked).toContainElement(screen.getByText('Choice 0'))
  update([{ id: 'new', label: 'Choice A' }, ...choices.slice(0, 79)])
  await user.keyboard('{Enter}')
  expect(edit).toHaveBeenCalledExactlyOnceWith(action, issues, 'id-0')
})
