import * as dropdown from '@radix-ui/react-dropdown-menu'
vi.mock('@radix-ui/react-dropdown-menu', async load => ({ ...await load<typeof dropdown>() }))
import type { Editor } from '@tiptap/react'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { MentionShell, pasteText, stubEditorEnvironment } from '@/test/mention-host-harness'
import type { Cycle } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchIssueRecord: vi.fn(), listProjectRecords: vi.fn(), listIssueRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/api')>(), ...api }))

import { resetAgentRecordCache } from '@/components/agent/agent-entity-fetch'
import { mentionFixture, mentionUrls } from '@/components/editor/mentions/mention-fixtures'
import { CycleActions } from './cycle-menus'

beforeEach(() => {
  for (const mock of [api.fetchIssueRecord, api.listProjectRecords, api.listIssueRecords]) mock.mockReset()
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  resetAgentRecordCache()
  stubEditorEnvironment()
})
afterEach(() => { vi.unstubAllGlobals() })

async function openEditor(user: ReturnType<typeof userEvent.setup>, cycle: Cycle, onUpdate: (input: unknown) => Promise<unknown>) {
  const data = mentionFixture()
  render(<MentionShell data={data}><CycleActions cycle={cycle} onReload={async () => undefined} onUpdate={onUpdate}/></MentionShell>)
  await user.click(screen.getByRole('button', { name: 'Open menu' }))
  await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name and description/ }))
  return screen.findByRole('dialog')
}

it('keeps the cycle name available to retry a refused save', async () => {
  const user = userEvent.setup()
  const update = vi.fn().mockRejectedValueOnce(new Error('Cycle refused')).mockResolvedValue(undefined)
  const dialog = await openEditor(user, mentionFixture().cycles[0], update)
  const name = within(dialog).getByLabelText('Cycle name')
  await user.clear(name)
  await user.type(name, 'Next')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(name).toHaveValue('Next')
  await user.click(within(dialog).getByRole('button', { name: 'Save' }))
  expect(update.mock.calls.map(([input]) => input.name)).toEqual(['Next', 'Next'])
  await waitFor(() => expect(dialog).not.toBeInTheDocument())
})

describe('cycle edit dialog mentions', () => {
  it('saves a cycle description that mentions a document and a pasted Flow URL', async () => {
    const user = userEvent.setup()
    const cycle = mentionFixture().cycles[0] as Cycle
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    const dialog = await openEditor(user, cycle, onUpdate)
    const box = within(dialog).getByRole('textbox', { name: 'Cycle description' })
    await user.click(box)
    // The dialog is modal (the page behind it is inert), so the "@" option is picked with the keyboard.
    await user.keyboard('Scope: @Launch')
    await screen.findByRole('option', { name: /Launch plan/ })
    await user.keyboard('{Enter}')
    pasteText(box, `${window.location.origin}${mentionUrls.project}`)
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="project"]')).toHaveTextContent('Project one'))
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(onUpdate).toHaveBeenCalled())
    const input = onUpdate.mock.calls[0][0] as { description: string }
    expect(input.description).toContain('[Launch plan](/workspace/document/plan-abc)')
    expect(input.description).toContain(`[Project one](${mentionUrls.project})`)
  })

  it('shows the saved mention as a chip when the dialog is opened again', async () => {
    const user = userEvent.setup()
    const cycle = { ...mentionFixture().cycles[0], description: 'Plan: [Launch plan](/workspace/document/plan-abc)' } as Cycle
    const dialog = await openEditor(user, cycle, vi.fn().mockResolvedValue(undefined))
    const box = within(dialog).getByRole('textbox', { name: 'Cycle description' })
    await waitFor(() => expect(box.querySelector('a[data-agent-entity="document"]')).toHaveTextContent('Launch plan'))
  })
})

describe('cycle edit dialog capacity', () => {
  it('labels all weekday columns and member capacities in Chinese', async ({ onTestFinished }) => {
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const data = mentionFixture(), user = userEvent.setup()
    const member = { ...data.users[0], displayName: 'Today' }
    render(<MentionShell data={data}><CycleActions cycle={data.cycles[0]} members={[member]} onUpdate={vi.fn()} onReload={vi.fn()}/></MentionShell>)
    await user.click(screen.getByRole('button', { name: '打开菜单' }))
    await user.click(await screen.findByRole('menuitem', { name: '编辑周期名称和描述…' }))
    const table = within(await screen.findByRole('table'))
    const days = ['周一', '周二', '周三', '周四', '周五', '周六', '周日']
    const [header, row] = table.getAllByRole('row')
    expect.soft(within(header).getAllByRole('columnheader').slice(1).map(cell => cell.textContent)).toEqual(days)
    expect.soft(row).toHaveTextContent('Today')
    const inputs = table.getAllByRole('spinbutton')
    expect(inputs).toHaveLength(7)
    days.forEach((day, index) => expect.soft(inputs[index]).toHaveAccessibleName(`Today 的${day}容量`))
  })

  it('keeps edited capacity and weekdays, follows untouched values and resets on reopen', async () => {
    const data = mentionFixture(), user = userEvent.setup()
    const member = data.users[0]
    const cycle = { ...data.cycles[0], capacityOverride: undefined, capacityByMember: undefined }
    const menu = (item: Cycle) => <MentionShell data={data}><CycleActions cycle={item} members={[member]} onUpdate={vi.fn()} onReload={vi.fn()}/></MentionShell>
    const view = render(menu(cycle))
    const open = async () => {
      await user.click(screen.getByRole('button', { name: 'Open menu' }))
      await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
      await screen.findByRole('dialog')
    }
    const field = (name: RegExp) => screen.getByRole('spinbutton', { name })
    await open()
    await user.type(field(/Cycle capacity/), '47')
    await user.clear(field(/mon capacity/))
    await user.type(field(/mon capacity/), '5')
    const remote = { ...cycle, capacityOverride: 20, capacityByMember: { [member.id]: { mon: 3, tue: 7 } } }
    view.rerender(menu(remote))
    expect.soft(field(/Cycle capacity/)).toHaveValue(47)
    expect.soft(field(/mon capacity/)).toHaveValue(5)
    expect(field(/tue capacity/)).toHaveValue(7)
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    await open()
    expect(field(/Cycle capacity/)).toHaveValue(20)
    expect(field(/mon capacity/)).toHaveValue(3)
    view.rerender(menu(cycle))
    expect(field(/Cycle capacity/)).toHaveValue(null)
    expect(field(/mon capacity/)).toHaveValue(0)
  })

  it.each(['unchanged', 'peer', 'weekday'])('checks normalized cycle details before saving (%s)', async mode => {
    const data = mentionFixture(), user = userEvent.setup(), update = vi.fn().mockResolvedValue(undefined)
    const member = data.users[0]
    const cycle = { ...data.cycles[0], name: 'Plan', capacityOverride: 12, capacityByMember: undefined }
    const menu = (item: Cycle) => <MentionShell data={data}><CycleActions cycle={item} members={[member]} onUpdate={update} onReload={vi.fn()}/></MentionShell>
    const { rerender } = render(menu(cycle))
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
    const dialog = await screen.findByRole('dialog')
    if (mode === 'peer') rerender(menu({ ...cycle, name: 'Next', description: 'Updated', capacityOverride: 14, capacityByMember: { [member.id]: { tue: 2 } } }))
    else {
      fireEvent.change(screen.getByLabelText('Cycle name'), { target: { value: ' Plan ' } })
      fireEvent.change(screen.getByRole('spinbutton', { name: /Cycle capacity/ }), { target: { value: '012' } })
      const day = screen.getByRole('spinbutton', { name: /mon capacity/ })
      fireEvent.change(day, { target: { value: '4' } })
      if (mode === 'unchanged') fireEvent.change(day, { target: { value: '0' } })
    }
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))
    if (mode === 'weekday') expect(update).toHaveBeenCalledWith(expect.objectContaining({ capacityByMember: { [member.id]: { mon: 4 } } }))
    else expect(update).not.toHaveBeenCalled()
    expect(dialog).not.toBeInTheDocument()
  })

  it('shows the automatic capacity, saves a typed override and leaves capacity out when untouched', async () => {
    const user = userEvent.setup()
    const cycle = { ...mentionFixture().cycles[0], capacity: 8, capacityAutomatic: 8, capacitySource: 'velocity', capacityOverride: undefined } as Cycle
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    let dialog = await openEditor(user, cycle, onUpdate)
    const field = within(dialog).getByRole('spinbutton', { name: /Cycle capacity/ })
    expect(field).toHaveValue(null)
    expect(field).toHaveAttribute('placeholder', 'Automatic (8 points)')
    expect(dialog).toHaveTextContent("Average completed in the team's last completed cycles (up to three).")
    await user.type(within(dialog).getByLabelText('Cycle name'), ' renamed')
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(1))
    expect(onUpdate.mock.calls[0][0]).not.toHaveProperty('capacity')

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name and description/ }))
    dialog = await screen.findByRole('dialog')
    await user.type(within(dialog).getByRole('spinbutton', { name: /Cycle capacity/ }), '12')
    expect(dialog).toHaveTextContent('Automatic (8 points)')
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalledTimes(2))
    expect(onUpdate.mock.calls[1][0]).toMatchObject({ capacity: 12 })
  })

  it('returns an override to automatic with "Use automatic"', async () => {
    const user = userEvent.setup()
    const cycle = { ...mentionFixture().cycles[0], capacity: 20, capacityAutomatic: 30, capacitySource: 'override', capacityOverride: 20 } as Cycle
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    const dialog = await openEditor(user, cycle, onUpdate)
    expect(within(dialog).getByRole('spinbutton', { name: /Cycle capacity/ })).toHaveValue(20)
    expect(dialog).toHaveTextContent('Automatic (30 points)')
    await user.click(within(dialog).getByRole('button', { name: 'Use automatic' }))
    expect(within(dialog).getByRole('spinbutton', { name: /Cycle capacity/ })).toHaveAttribute('placeholder', 'Automatic (30 points)')
    expect(dialog).toHaveTextContent('Saving returns the cycle to the automatic capacity.')
    await user.click(within(dialog).getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalled())
    expect(onUpdate.mock.calls[0][0]).toMatchObject({ capacity: null })
  })
})

describe('cycle date actions', () => {
  const scheduled = (id: string, number: number, status: Cycle['status'], start: string, end: string) => ({ ...mentionFixture().cycles[0], id, number, name: `Cycle ${number}`, status, startsAt: `${start}T00:00:00Z`, endsAt: `${end}T00:00:00Z` }) as Cycle
  const c1 = scheduled('c1', 1, 'current', '2026-10-28', '2026-11-15')
  const c2 = scheduled('c2', 2, 'upcoming', '2026-11-30', '2026-12-13')
  const c3 = scheduled('c3', 3, 'upcoming', '2026-12-28', '2027-01-10')
  beforeEach(() => { vi.useFakeTimers({ toFake: ['Date'] }); vi.setSystemTime(new Date('2026-10-28T08:00:00Z')) })
  afterEach(() => { vi.useRealTimers() })

  function renderActions(cycle: Cycle, cycles: Cycle[], handlers: { onUpdate?: (input: unknown) => Promise<unknown>; onStart?: () => Promise<unknown> } = {}) {
    render(<MentionShell data={mentionFixture()}><CycleActions cycle={cycle} cycles={cycles} onReload={async () => undefined} onUpdate={handlers.onUpdate ?? vi.fn().mockResolvedValue(undefined)} onStart={handlers.onStart ?? vi.fn().mockResolvedValue(undefined)}/></MentionShell>)
  }
  async function openDates(user: ReturnType<typeof userEvent.setup>) {
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    ;(await screen.findByRole('menuitem', { name: 'Change cycle dates' })).focus()
    await user.keyboard('{ArrowRight}')
    await screen.findByRole('menuitem', { name: 'Move end date…' })
  }
  // Submenu items are chosen with the keyboard, as pointer moves close a submenu in jsdom.
  async function choose(user: ReturnType<typeof userEvent.setup>, name: string) {
    screen.getByRole('menuitem', { name }).focus()
    await user.keyboard('{Enter}')
  }
  const dayButton = (year: number, month: number, date: number) => screen.getByRole('button', { name: new Date(year, month - 1, date).toLocaleDateString() })

  it.each(['start', 'end'] as const)('keeps a selected %s date on refresh until the editor is closed', async mode => {
    const data = mentionFixture(), user = userEvent.setup()
    const menu = (cycle: Cycle) => <MentionShell data={data}><CycleActions cycle={cycle} cycles={[c1, cycle, c3]} onUpdate={vi.fn()} onReload={vi.fn()}/></MentionShell>
    const view = render(menu(c2))
    const start = mode === 'start'
    const open = async () => {
      await openDates(user)
      await choose(user, `Move ${mode} date…`)
      return screen.findByRole('button', { name: start ? 'Start date' : 'End date' })
    }
    const date = await open()
    const remote = { ...c2, startsAt: '2026-11-29T00:00:00Z', endsAt: '2026-12-12T00:00:00Z' }
    view.rerender(menu(remote))
    expect(date).toHaveTextContent(start ? '2026/11/29' : '2026/12/12')
    await user.click(date)
    await user.click(start ? dayButton(2026, 11, 28) : dayButton(2026, 12, 11))
    view.rerender(menu(c2))
    expect(date).toHaveTextContent(start ? '2026/11/28' : '2026/12/11')
    await user.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(await open()).toHaveTextContent(start ? '2026/11/30' : '2026/12/13')
  })

  it.each(['UTC midnight', 'visibility restoration'])('refreshes an idle date editor on %s', async wake => {
    renderActions(c1, [c1, c2, c3])
    await openDates(userEvent.setup())
    vi.useRealTimers()
    vi.useFakeTimers({ now: new Date('2026-11-02T23:59:59Z'), toFake: ['Date', 'setTimeout', 'clearTimeout'] })
    fireEvent.keyDown(screen.getByRole('menuitem', { name: 'Move end date…' }), { key: 'Enter' })
    act(() => vi.advanceTimersByTime(1))
    const dialog = screen.getByRole('dialog', { name: 'Change cycle end date' })
    if (wake === 'UTC midnight') act(() => vi.advanceTimersByTime(2000))
    else {
      vi.setSystemTime(new Date('2026-11-03T12:00:00Z'))
      act(() => { document.dispatchEvent(new Event('visibilitychange')) })
    }
    fireEvent.click(within(dialog).getByRole('button', { name: 'End date' }))
    expect(dayButton(2026, 11, 2)).toBeDisabled()
    expect(dayButton(2026, 11, 3)).toBeEnabled()
    act(() => vi.advanceTimersByTime(new Date('2026-11-04T00:00:01Z').getTime() - Date.now()))
    expect(dayButton(2026, 11, 3)).toBeDisabled()
    expect(dayButton(2026, 11, 4)).toBeEnabled()
  })

  it('refreshes the earliest end date on the first render of the next day', async () => {
    const user = userEvent.setup()
    const data = mentionFixture()
    const cycles = [c1, c2, c3]
    const menu = () => <MentionShell data={data}><CycleActions cycle={c1} cycles={cycles} onReload={vi.fn()} onUpdate={vi.fn()}/></MentionShell>
    const view = render(menu())
    await openDates(user)
    await choose(user, 'Move end date…')
    const dialog = await screen.findByRole('dialog', { name: 'Change cycle end date' })
    vi.setSystemTime(new Date('2026-11-03T08:00:00Z'))
    view.rerender(menu())
    await user.click(within(dialog).getByRole('button', { name: 'End date' }))
    expect(dayButton(2026, 11, 2)).toBeDisabled()
    expect(dayButton(2026, 11, 3)).toBeEnabled()
  })

  it('offers only "Move end date…" on the current cycle and no way to complete it', async () => {
    const user = userEvent.setup()
    renderActions(c1, [c1, c2, c3])
    await openDates(user)
    expect(screen.queryByRole('menuitem', { name: 'Move start date…' })).toBeNull()
    expect(screen.queryByRole('menuitem', { name: /Complete cycle/ })).toBeNull()
    expect(screen.queryByRole('menuitem', { name: /Start cycle today/ })).toBeNull()
  })

  it('does not start the next cycle today while another cycle is current', async () => {
    const user = userEvent.setup()
    renderActions(c2, [c1, c2, c3])
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await screen.findByRole('menuitem', { name: 'Change cycle dates' })
    expect(screen.queryByRole('menuitem', { name: /Start cycle today/ })).toBeNull()
  })

  it('dismisses Start when another cycle becomes current and stays closed if eligibility returns', async () => {
    const data = mentionFixture(), user = userEvent.setup()
    const first = vi.fn(), latest = vi.fn()
    const menu = (cycles: Cycle[], onStart: () => Promise<unknown>) =>
      <MentionShell data={data}><CycleActions cycle={c2} cycles={cycles} onReload={vi.fn()} onUpdate={vi.fn()} onStart={onStart}/></MentionShell>
    const view = render(menu([c2, c3], first))
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Start cycle today…' }))
    const dialog = await screen.findByRole('dialog', { name: 'Start Cycle 2 today?' })
    view.rerender(menu([c1, c2, c3], latest))
    expect(dialog).not.toBeInTheDocument()
    view.rerender(menu([c2, c3], latest))
    expect(screen.queryByRole('dialog')).toBeNull()
    expect(first).not.toHaveBeenCalled()
    expect(latest).not.toHaveBeenCalled()
  })

  it('starts the next upcoming cycle today after a confirmation when no cycle is current', async () => {
    const user = userEvent.setup()
    const onStart = vi.fn().mockResolvedValue(undefined)
    const completed = { ...c1, status: 'completed' } as Cycle
    renderActions(c2, [completed, c2, c3], { onStart })
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Start cycle today…' }))
    const dialog = await screen.findByRole('dialog', { name: 'Start Cycle 2 today?' })
    expect(dialog).toHaveTextContent('The upcoming cycle’s start date will be moved to today.')
    await user.click(within(dialog).getByRole('button', { name: 'Confirm' }))
    await waitFor(() => expect(onStart).toHaveBeenCalledTimes(1))
  })

  it("confirms an end moved into the next cycle, which moves that cycle's start", async () => {
    const user = userEvent.setup()
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    renderActions(c1, [c1, c2, c3], { onUpdate })
    await openDates(user)
    await choose(user, 'Move end date…')
    const dialog = await screen.findByRole('dialog', { name: 'Change cycle end date' })
    await user.click(within(dialog).getByRole('button', { name: 'End date' }))
    await user.click(await screen.findByRole('button', { name: 'Next month' }))
    expect(dayButton(2026, 12, 13)).toBeDisabled()
    await user.click(dayButton(2026, 12, 4))
    await user.click(within(dialog).getByRole('button', { name: 'Apply' }))
    const confirm = await screen.findByRole('dialog', { name: 'Change end date for Cycle 1' })
    expect(confirm).toHaveTextContent('The next cycle’s start date will be moved to accommodate this change.')
    expect(onUpdate).not.toHaveBeenCalled()
    await user.click(within(confirm).getByRole('button', { name: 'Confirm' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalledWith({ endsAt: '2026-12-04' }))
  })

  it('saves an earlier end that leaves the next cycle alone without asking', async () => {
    const user = userEvent.setup()
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    renderActions(c1, [c1, c2, c3], { onUpdate })
    await openDates(user)
    await choose(user, 'Move end date…')
    const dialog = await screen.findByRole('dialog', { name: 'Change cycle end date' })
    await user.click(within(dialog).getByRole('button', { name: 'End date' }))
    await user.click(await screen.findByRole('button', { name: 'Previous month' }))
    expect(dayButton(2026, 10, 28)).toBeDisabled()
    await user.click(dayButton(2026, 10, 29))
    await user.click(within(dialog).getByRole('button', { name: 'Apply' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalledWith({ endsAt: '2026-10-29' }))
    expect(screen.queryByRole('dialog', { name: /Change end date for/ })).toBeNull()
  })

  it('asks how a moved start affects future cycles and names the previous cycle it shortens', async () => {
    const user = userEvent.setup()
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    renderActions(c2, [c1, c2, c3], { onUpdate })
    await openDates(user)
    await choose(user, 'Move start date…')
    const dialog = await screen.findByRole('dialog', { name: 'Change cycle start date' })
    await user.click(within(dialog).getByRole('button', { name: 'Start date' }))
    await user.click(await screen.findByRole('button', { name: new Date(2026, 10, 9).toLocaleDateString() }))
    await user.click(within(dialog).getByRole('button', { name: 'Apply' }))
    const confirm = await screen.findByRole('dialog', { name: 'Change start date for Cycle 2' })
    expect(confirm).toHaveTextContent('The end date of Cycle 1 will be moved to accommodate this cycle’s new start date.')
    expect(within(confirm).getByRole('radio', { name: 'Change this cycle’s start date only' })).toBeChecked()
    await user.click(within(confirm).getByRole('radio', { name: 'Change this and future cycle start dates' }))
    await user.click(within(confirm).getByRole('button', { name: 'Confirm' }))
    await waitFor(() => expect(onUpdate).toHaveBeenCalledWith({ startsAt: '2026-11-09', shiftFollowing: true }))
  })
})

it('keeps a changed cycle name until Save or Cancel and reopens with the newest name', async () => {
  const data = mentionFixture(), user = userEvent.setup(), save = vi.fn().mockResolvedValue(undefined)
  const view = (name: string) => <MentionShell data={data}><CycleActions cycle={{ ...data.cycles[0], name }} onUpdate={save} onReload={vi.fn()}/></MentionShell>
  const { rerender } = render(view('Initial'))
  const open = async () => {
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
    return screen.findByLabelText('Cycle name')
  }
  const input = await open()
  rerender(view('New'))
  expect(input).toHaveValue('New')
  await user.clear(input)
  await user.type(input, 'Local')
  rerender(view('Remote'))
  expect(input).toHaveFocus()
  await user.keyboard(' more')
  expect(input).toHaveValue('Local more')
  await user.keyboard('{Escape}')
  expect(save).not.toHaveBeenCalled()
  const again = await open()
  expect(again).toHaveValue('Remote')
  await user.clear(again)
  await user.type(again, 'Next')
  rerender(view('Later'))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(expect.objectContaining({ name: 'Next' }))
})

it('keeps cycle options idle and uses a remote favorite and the latest action on first open', async () => {
  const root = vi.spyOn(dropdown, 'Root')
  try {
    const data = mentionFixture()
    const cycle = { ...data.cycles[0], favorite: false }
    const current = vi.fn().mockResolvedValue(undefined)
    const menu = (item: Cycle, onUpdate = vi.fn()) =>
      <MentionShell data={data}><CycleActions cycle={item} onReload={vi.fn()} onUpdate={onUpdate}/></MentionShell>
    const page = render(menu(cycle))
    expect(root).toHaveBeenCalled()
    root.mockClear()
    page.rerender(menu(cycle))
    expect.soft(root).not.toHaveBeenCalled()
    const updated = { ...cycle, favorite: true }
    page.rerender(menu(updated))
    page.rerender(menu(updated, current))
    await userEvent.click(screen.getByRole('button', { name: 'Open menu' }))
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Unfavorite' }))
    expect(current).toHaveBeenCalledWith({ favorite: false })
  } finally { root.mockRestore() }
})

it('keeps both cycle edits across refresh and resets the description on reopen', async () => {
  const data = mentionFixture(), user = userEvent.setup(), save = vi.fn().mockResolvedValue(undefined)
  const page = (name: string) => <MentionShell data={data}><CycleActions cycle={{ ...data.cycles[0], name, description: 'Old' }} onUpdate={save} onReload={vi.fn()}/></MentionShell>
  const { rerender } = render(page('Initial'))
  const open = async () => {
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
    return await screen.findByLabelText('Cycle description') as HTMLElement & { editor: Editor }
  }
  const box = await open()
  const input = screen.getByLabelText('Cycle name')
  await user.clear(input)
  await user.type(input, 'Local')
  act(() => { box.focus(); box.editor.commands.insertContent('Local ') })
  rerender(page('Renamed'))
  expect(box).toHaveFocus()
  act(() => { box.editor.commands.insertContent('more ') })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledWith(expect.objectContaining({ name: 'Local', description: 'Local more Old' }))
  expect(await open()).toHaveTextContent(/^Old$/)
})

it('keeps the cycle dialog open on Escape during composition', async () => {
  const save = vi.fn()
  const dialog = await openEditor(userEvent.setup(), mentionFixture().cycles[0], save)
  const name = within(dialog).getByLabelText('Cycle name')
  fireEvent.change(name, { target: { value: 'Draft' } })
  fireEvent.keyDown(name, { key: 'Escape', isComposing: true })
  expect(screen.queryByLabelText('Cycle name')).toHaveValue('Draft')
  fireEvent.keyDown(name, { key: 'Escape' })
  expect(screen.queryByLabelText('Cycle name')).toBeNull()
  expect(save).not.toHaveBeenCalled()
})

it.each(['Remote', ''])('defers a cycle description change to %j until blur and starts fresh Undo history', async description => {
  const data = mentionFixture(), user = userEvent.setup(), save = vi.fn().mockResolvedValue(undefined)
  const page = (text: string) => <MentionShell data={data}>
    <CycleActions cycle={{ ...data.cycles[0], description: text }} onUpdate={save} onReload={vi.fn()}/>
  </MentionShell>
  const { rerender } = render(page('Old text'))
  await user.click(screen.getByRole('button', { name: 'Open menu' }))
  await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
  const field = () => screen.getByLabelText('Cycle description') as HTMLElement & { editor: Editor }
  const box = field()
  act(() => { box.focus(); box.editor.commands.setTextSelection({ from: 2, to: 5 }) })
  rerender(page(description))
  expect(field()).toBe(box)
  expect(box).toHaveFocus()
  expect(box).toHaveTextContent('Old text')
  expect(box.editor.state.selection).toMatchObject({ from: 2, to: 5 })
  await user.click(screen.getByLabelText('Cycle name'))
  expect(field().textContent).toBe(description)
  expect(field().editor.can().undo()).toBe(false)
  expect(save).not.toHaveBeenCalled()
  fireEvent.change(screen.getByLabelText('Cycle name'), { target: { value: 'Renamed' } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ name: 'Renamed', description }))
})

it('keeps typing in a focused cycle description through a matching update and a clear', async () => {
  const data = mentionFixture(), user = userEvent.setup(), save = vi.fn().mockResolvedValue(undefined)
  const page = (description: string) => <MentionShell data={data}>
    <CycleActions cycle={{ ...data.cycles[0], description }} onUpdate={save} onReload={vi.fn()}/>
  </MentionShell>
  const { rerender } = render(page('Old'))
  await user.click(screen.getByRole('button', { name: 'Open menu' }))
  await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
  const box = screen.getByLabelText('Cycle description') as HTMLElement & { editor: Editor }
  act(() => { box.focus(); box.editor.commands.setTextSelection(4) })
  rerender(page('Remote'))
  expect(box).toHaveFocus()
  act(() => { box.editor.commands.insertContent(' draft') })
  rerender(page('Old draft'))
  rerender(page(''))
  expect(box).toHaveFocus()
  expect(box).toHaveTextContent('Old draft')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ description: 'Old draft' }))
})

async function cycleDraft(initial = 'Old') {
  const data = mentionFixture(), user = userEvent.setup(), save = vi.fn().mockResolvedValue(undefined)
  const page = (name: string, description: string) => <MentionShell data={data}>
    <CycleActions cycle={{ ...data.cycles[0], name, description }} onUpdate={save} onReload={vi.fn()}/>
  </MentionShell>
  const { rerender } = render(page('Original', initial))
  const open = async () => {
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: /Edit cycle name/ }))
    return screen.findByLabelText('Cycle name')
  }
  const name = await open()
  const box = screen.getByLabelText('Cycle description') as HTMLElement & { editor: Editor }
  return { name, box, user, save, open, refresh: (next: string, description = 'Old') => rerender(page(next, description)) }
}

it.each(['before', 'after'])('releases an undone cycle description when a change arrives %s blur', async timing => {
  const { name, box, user, save, refresh } = await cycleDraft()
  act(() => { box.focus(); box.editor.commands.setTextSelection(4); box.editor.commands.insertContent(' suffix') })
  expect(box).toHaveTextContent('Old suffix')
  act(() => { box.editor.commands.undo(); box.editor.commands.setTextSelection({ from: 1, to: 3 }) })
  expect(box).toHaveTextContent(/^Old$/)
  if (timing === 'before') refresh('Original', 'Peer')
  expect(box).toHaveFocus()
  expect(box.editor.state.selection).toMatchObject({ from: 1, to: 3 })
  await user.click(name)
  if (timing === 'after') refresh('Original', 'Peer')
  expect(save).not.toHaveBeenCalled()
  fireEvent.change(name, { target: { value: 'Renamed' } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ name: 'Renamed', description: 'Peer' }))
})

it('keeps a typed cycle name through a match for this visit only', async () => {
  const { name, user, save, refresh, open } = await cycleDraft()
  refresh('Fresh')
  expect(name).toHaveValue('Fresh')
  await user.clear(name)
  await user.keyboard('Local')
  refresh('Local')
  refresh('Other')
  expect(name).toHaveFocus()
  expect(name).toHaveValue('Local')
  expect(save).not.toHaveBeenCalled()
  await user.keyboard(' more')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ name: 'Local more' }))
  expect(await open()).toHaveValue('Other')
})

it('keeps cycle fields read only during save and restores editing on refusal', async () => {
  const { name, box, user, save } = await cycleDraft()
  let refuse!: () => void
  save.mockReturnValueOnce(new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
  await user.clear(name)
  await user.keyboard('First')
  fireEvent.click(screen.getByRole('button', { name: 'Save' }))
  expect(name).toHaveFocus()
  await user.keyboard(' next')
  expect(name).toHaveValue('First')
  expect(name).toHaveAttribute('readonly')
  expect(box.editor.isEditable).toBe(false)
  expect(screen.getByRole('spinbutton', { name: /Cycle capacity/ })).toHaveAttribute('readonly')
  await act(async () => refuse())
  expect(box.editor.isEditable).toBe(true)
  expect(name).toHaveFocus()
  await user.keyboard(' again')
  expect(name).toHaveValue('First again')
  expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ name: 'First' }))
})

it('keeps a reopened cycle draft when the previous save succeeds', async () => {
  const { name, user, save, open } = await cycleDraft()
  let finish!: () => void
  save.mockReturnValueOnce(new Promise<void>(resolve => { finish = resolve }))
  fireEvent.change(name, { target: { value: 'First' } })
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await user.keyboard('{Escape}')
  const next = await open()
  await user.clear(next)
  await user.keyboard('Latest')
  await act(async () => finish())
  expect(next).toHaveFocus()
  expect(next).toHaveValue('Latest')
  expect(save).toHaveBeenCalledOnce()
})

it.each([
  ['- Old', 6, true], ['__Old__', 4, true], ['__Old__', 4, false],
] as const)('releases undone formatting in %s at %i (blur %s)', async (original, end, blur) => {
  const { name, box, user, save, refresh } = await cycleDraft(original)
  fireEvent.change(name, { target: { value: 'Renamed' } })
  act(() => { box.focus(); box.editor.commands.insertContentAt(end, ' suffix') })
  expect(box).toHaveTextContent('Old suffix')
  act(() => { box.editor.commands.undo() })
  expect(box).toHaveTextContent(/^Old$/)
  if (blur) await user.click(name)
  refresh('Original', 'Peer')
  if (blur) expect(screen.getByLabelText('Cycle description')).toHaveTextContent('Peer')
  else expect(box).toHaveFocus()
  expect(save).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(save).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ name: 'Renamed', description: 'Peer' })))
})
