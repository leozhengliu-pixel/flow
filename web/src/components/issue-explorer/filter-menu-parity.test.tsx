import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import panelStyles from './saved-view-panels.module.css'
import { SavedViewDetailsPanel } from './saved-view-panels'
import * as dropdown from '@radix-ui/react-dropdown-menu'
vi.mock('@radix-ui/react-dropdown-menu', async load => ({ ...await load<typeof dropdown>() }))
import { fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { translateToChinese } from '@/i18n/translate'
import { MyIssuesFilterMenu } from '@/components/my-issues/my-issues-filter-menu'
import { MyIssuesPhoneFilterIcon } from '@/components/my-issues/my-issues-phone-filter-icons'
import type { MyIssuesFilterKey, MyIssuesFilterOption } from '@/components/my-issues/my-issues-surface'
import type { SavedView, Team, User } from '@/types/flow'
import * as api from '@/lib/api'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { explorerPropertyOptions } from './issue-explorer-model'
import { dateFilterMenu } from './issue-date-filter'
import { SavedViewMenu } from './saved-view-editor'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
const layout=vi.hoisted(()=>({desktop:false}))
vi.mock('@/hooks/use-desktop-layout',()=>({useDesktopLayout:()=>layout.desktop}))
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

beforeEach(() => {localStorage.setItem('flow:locale', 'en-US');layout.desktop=false})

const view = { id: 'view-1', name: 'Urgent todo', description: '', scope: 'workspace', resource: 'issues', view: 'all', filters: [], display: {}, createdAt: '', updatedAt: '' } as SavedView
const users = [{ id: 'user-1', name: 'Dev User', displayName: 'Dev User', email: 'dev@example.com', active: true }] as User[]
const teams = [{ id: 'team-1', name: 'Alpha', key: 'ALP' }] as Team[]

/** Every visible label sits in an element: a bare text node would paint under the row's highlight layer. */
function expectNoBareText(row: HTMLElement) {
  const bare = [...row.childNodes].filter(node => node.nodeType === Node.TEXT_NODE && node.textContent?.trim())
  expect(bare, row.textContent ?? '').toHaveLength(0)
}

it('requests no pages on Relations hover and shows scoped counts in search', async () => {
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
  const relations = explorerPropertyOptions(data).relations
  const list = vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items: [makeIssue({ parentId: 'parent' })], hasMore: false, total: 1 })
  try {
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button>Filter</button>} availableFields={['relations']} issueCountScope={{ data, query: {} }} options={() => relations} onOpenChange={vi.fn()} onToggle={vi.fn()}/></I18nProvider>)
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Relations/ }))
    const menu = await screen.findByRole('listbox', { name: 'Relations' })
    expect(within(menu).getByRole('option', { name: 'Sub-issues' })).toBeInTheDocument()
    expect.soft(list).toHaveBeenCalledTimes(0)
    fireEvent.change(screen.getByPlaceholderText('Add Filter…'), { target: { value: 'Sub-issues' } })
    expect(await screen.findByText('1 issue')).toBeInTheDocument()
    expect(list).toHaveBeenCalledTimes(1)
  } finally { list.mockRestore() }
})

describe("saved view '…' menu", () => {
  it("matches the reference app's items, order, icons and wrapped labels (no Share view)", async () => {
    const user = userEvent.setup()
    render(<I18nProvider><SavedViewMenu view={view} users={users} teams={teams} onEdit={vi.fn()} onDuplicate={vi.fn()} onUpdate={vi.fn()} onSetSubscriptionEvents={vi.fn()} onCopy={vi.fn()} onExport={vi.fn()} onDelete={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Issue view options' }))
    const menu = screen.getByRole('menu')
    const rows = within(menu).getAllByRole('menuitem')
    expect(rows.map(row => row.textContent?.replace('▶', '').trim())).toEqual(['Edit…', 'Duplicate…', 'Owner', 'Move to', 'Subscribe', 'Configure custom view Slack notifications…', 'Copy link', 'Export issues as CSV…', 'Delete'])
    expect(within(menu).getAllByRole('separator')).toHaveLength(3)
    for (const row of rows) {
      expectNoBareText(row)
      expect(row.querySelector('svg'), row.textContent ?? '').not.toBeNull()
    }
    expect(within(menu).queryByText(/Share view|Disable public link/)).not.toBeInTheDocument()
    expect(rows.filter(row => row.textContent?.includes('▶')).map(row => row.textContent?.replace('▶', ''))).toEqual(['Owner', 'Move to', 'Subscribe'])
    expect(within(menu).getByRole('menuitem', { name: 'Configure custom view Slack notifications…' })).toHaveAttribute('href', expect.stringMatching(/\/settings\/integrations\/slack$/))
    expect(within(menu).getByRole('menuitem', { name: 'Delete' })).not.toHaveAttribute('data-danger')
  })

  it('translates every item in Chinese', async () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const user = userEvent.setup()
    render(<I18nProvider><SavedViewMenu view={view} users={users} teams={teams} onEdit={vi.fn()} onDuplicate={vi.fn()} onUpdate={vi.fn()} onSetSubscriptionEvents={vi.fn()} onCopy={vi.fn()} onExport={vi.fn()} onDelete={vi.fn()}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: '事项视图选项' }))
    const labels = within(screen.getByRole('menu')).getAllByRole('menuitem').map(row => row.textContent?.replace('▶', '').trim())
    expect(labels).toEqual(['编辑…', '复制…', '所有者', '移动到', '订阅', '配置自定义视图 Slack 通知…', '复制链接', '将事项导出为 CSV…', '删除'])
  })
})

const statusOptions: MyIssuesFilterOption[] = [{ id: 'todo', label: 'Todo', kind: 'status', stateType: 'unstarted', count: 2 }]
const options = (field: MyIssuesFilterKey) => field === 'dates' ? dateFilterMenu() : field === 'status' ? statusOptions : undefined

describe('filter menus', () => {
  it('keeps the desktop root compact while retaining the full advanced inventory', async () => {
    layout.desktop=true
    const props={open:true,trigger:<button type="button">Filter</button>,options,onOpenChange:vi.fn(),onToggle:vi.fn()}
    const {rerender}=render(<I18nProvider><MyIssuesFilterMenu {...props}/></I18nProvider>)
    for(const name of ['Team','Estimate','Suggested label','Auto-closed'])expect(screen.getByRole('option',{name:new RegExp(`^${name}`)})).toBeVisible()
    for(const name of ['Triage Intelligence','Releases'])expect(screen.queryByRole('option',{name:new RegExp(`^${name}`)})).toBeNull()
    rerender(<I18nProvider><MyIssuesFilterMenu {...props} variant="advanced"/></I18nProvider>)
    for(const name of ['Triage Intelligence','Releases','Auto-closed'])expect(screen.getByRole('option',{name:new RegExp(`^${name}`)})).toBeVisible()
  })
  it('aligns "Add filter group" with the other rows: a 16px glyph in the shared icon slot', async () => {
    render(<I18nProvider><MyIssuesFilterMenu open variant="advanced" trigger={<button type="button">Filter</button>} options={options} onOpenChange={vi.fn()} onToggle={vi.fn()} onAddGroup={vi.fn()}/></I18nProvider>)
    const group = await screen.findByRole('option', { name: /Add filter group/ })
    const status = screen.getByRole('option', { name: /Status/ })
    expectNoBareText(group)
    expect(group.className).toBe(status.className)
    const [groupIcon, statusIcon] = [group.firstElementChild!, status.firstElementChild!]
    expect(groupIcon.className).toBe(statusIcon.className)
    expect(groupIcon.querySelector('svg[data-flow-glyph="filterGroup"]')).not.toBeNull()
    expect(group.textContent).not.toContain('( )')
  })

  it('nests Dates › Due date › presets beside each other, one level above the parent, without phantom columns', async () => {
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} options={options} onOpenChange={vi.fn()} onToggle={vi.fn()} onAdvanced={vi.fn()}/></I18nProvider>)
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Dates/ }))
    const dates = await screen.findByRole('listbox', { name: 'Dates' })
    const datesMenu = dates.closest('[data-level="1"]') as HTMLElement
    expect(datesMenu).toHaveStyle({ zIndex: '601' })
    // A category menu: search kept for typing but hidden, icon-first rows, the reference app's ▶ marker, no checkbox column.
    expect(datesMenu.querySelector('[data-hidden]')).not.toBeNull()
    const due = within(dates).getByRole('option', { name: /Due date/ })
    expect(due).toHaveAttribute('data-row-kind', 'icon')
    expect(due.querySelector('[role=checkbox]')).toBeNull()
    expect(due.firstElementChild?.querySelector('svg[data-flow-glyph="dates"]')).not.toBeNull()
    expect(due.lastElementChild?.textContent).toBe('▶')
    fireEvent.pointerMove(due, { pointerType: 'mouse' })
    const presets = await screen.findByRole('listbox', { name: 'Due date' })
    const presetsMenu = presets.closest('[data-level="2"]') as HTMLElement
    expect(presetsMenu).toHaveStyle({ zIndex: '602' })
    expect(presetsMenu.querySelector('[data-hidden]')).toBeNull()
    const overdue = within(presets).getByRole('option', { name: 'Overdue' })
    expect(overdue).toHaveAttribute('data-row-kind', 'plain')
    expect(overdue.querySelector('svg, [role=checkbox]')).toBeNull()
    // Hovering a sibling row closes the open nested submenu (one submenu per level).
    fireEvent.pointerMove(within(dates).getByRole('option', { name: /Created date/ }), { pointerType: 'mouse' })
    expect(await screen.findByRole('listbox', { name: 'Created date' })).toBeInTheDocument()
    expect(screen.queryByRole('listbox', { name: 'Due date' })).not.toBeInTheDocument()
  })

  it('keeps the checkbox column (and counts) only on selectable values', async () => {
    const relations = (field: MyIssuesFilterKey) => field === 'relations' ? [{ id: 'parent_of', label: 'Parent issues', count: 3 }] : options(field)
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} options={relations} onOpenChange={vi.fn()} onToggle={vi.fn()}/></I18nProvider>)
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Status/ }))
    const todo = within(await screen.findByRole('listbox', { name: 'Status' })).getByRole('option', { name: /Todo/ })
    expect(todo).toHaveAttribute('data-row-kind', 'check')
    expect(todo.querySelector('[role=checkbox]')).not.toBeNull()
    expect(todo).toHaveTextContent('2 issues')
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Relations/ }))
    const parent = within(await screen.findByRole('listbox', { name: 'Relations' })).getByRole('option', { name: /Parent issues/ })
    expect(parent).toHaveAttribute('data-row-kind', 'icon')
    expect(parent.querySelector('[role=checkbox]')).toBeNull()
    expect(parent).not.toHaveTextContent('3 issues')
  })
})

describe('filter labels in Chinese', () => {
  it('keeps Agent consistent with settings and session labels', () => {
    expect(translateToChinese('Agent')).toBe('Agent')
    expect(translateToChinese('Agent Session')).toBe('Agent 会话')
    expect(translateToChinese('Any agent')).toBe('任意 Agent')
    expect(translateToChinese('No agent')).toBe('无 Agent')
  })
})

describe('phone filter glyphs', () => {
  it('uses the team and estimate glyphs instead of the link fallback', () => {
    const { container } = render(<><MyIssuesPhoneFilterIcon field="team" fallback={<span>fallback</span>}/><MyIssuesPhoneFilterIcon field="estimate" fallback={<span>fallback</span>}/></>)
    expect(screen.queryByText('fallback')).toBeNull()
    const icons = container.querySelectorAll('svg')
    expect(icons[0].querySelectorAll('path')).toHaveLength(3)
    expect(icons[0].querySelector('path')).toHaveAttribute('d', expect.stringContaining('M12.5 13.5V15'))
    expect(icons[1].querySelector('path')).toHaveAttribute('d', expect.stringContaining('M3.741 14.5'))
  })
})

it('keeps view options idle and uses the new permissions and latest action on first open', async () => {
  const root = vi.spyOn(dropdown, 'Root')
  try {
    const current = vi.fn()
    const menu = (onDuplicate?: () => void) => <I18nProvider><SavedViewMenu view={view} users={users} teams={teams}
      subscriptionEvents={['created']} onEdit={vi.fn()} onDuplicate={onDuplicate} onDelete={vi.fn()}/></I18nProvider>
    const page = render(menu())
    expect(root).toHaveBeenCalled()
    root.mockClear()
    page.rerender(menu())
    expect.soft(root).not.toHaveBeenCalled()
    page.rerender(menu(vi.fn()))
    page.rerender(menu(current))
    await userEvent.click(screen.getByRole('button', { name: 'Issue view options' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Duplicate…' }))
    expect(current).toHaveBeenCalledOnce()
  } finally { root.mockRestore() }
})

testLocalizedStyle('inline saved view menu', t => {
  const data = makeBootstrap()
  const menu = <SavedViewMenu view={view} users={users} teams={teams} onEdit={vi.fn()} onDuplicate={vi.fn()} onUpdate={vi.fn()} onSetSubscriptionEvents={vi.fn()} onCopy={vi.fn()} onExport={vi.fn()} onDelete={vi.fn()}/>
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={menu} onClose={vi.fn()} onSummaryItemSelect={vi.fn()}
    onToggleFavorite={vi.fn()} rows={[]} users={users} viewerId={data.viewer.id} view={view} workspace={data.workspace}/></I18nProvider>)
  loadStyleRules('components/issue-explorer/saved-view-panels.module', '.identityCard', panelStyles)
  const button = screen.getByLabelText(t('Issue view options'))
  expect(getComputedStyle(button).width).toBe('24px')
  expect(getComputedStyle(button).marginLeft).toBe('4px')
})

it.each(['click', 'Enter', ' ', 'ArrowDown', 'mouse', 'touch', 'pen'])('opens saved view options on first %s and uses the current copy action', async input => {
  const old = vi.fn(), current = vi.fn()
  const menu = (copy: () => void) => <I18nProvider><SavedViewMenu view={view}
    onCopy={copy} onEdit={vi.fn()} onDelete={vi.fn()}/></I18nProvider>
  const page = render(menu(old), { reactStrictMode: true })
  const trigger = screen.getByRole('button', { name: 'Issue view options' })
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  page.rerender(menu(current))
  if (input === 'click') fireEvent.click(trigger, { detail: 0 })
  else if (input === 'mouse' || input === 'touch' || input === 'pen') {
    fireEvent.pointerDown(trigger, { pointerType: input, button: 0 })
    const opened = screen.getByRole('menu')
    fireEvent.pointerUp(trigger, { pointerType: input, button: 0 })
    fireEvent.click(trigger, { detail: input === 'mouse' ? 1 : 0 })
    expect(screen.getByRole('menu')).toBe(opened)
  } else {
    trigger.focus()
    fireEvent.keyDown(trigger, { key: input })
  }
  expect(trigger).toHaveAttribute('aria-expanded', 'true')
  fireEvent.click(screen.getByRole('menuitem', { name: /Copy link/ }))
  expect(current).toHaveBeenCalledOnce()
  expect(old).not.toHaveBeenCalled()
})
