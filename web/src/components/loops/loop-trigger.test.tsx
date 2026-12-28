import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { translateToChinese } from '@/i18n/translate'
import { makeBootstrap } from '@/test/fixtures'
import { compactAge, formatScheduleDate, formatTime12, relativeTime, triggerSummary, WEEKDAYS } from './loop-model'
import { LoopTriggerEditor } from './loop-trigger'

function renderTrigger(props: Partial<Parameters<typeof LoopTriggerEditor>[0]> = {}) {
  const onChange = vi.fn()
  const data = makeBootstrap()
  const editor = (current: typeof props) => (
    <I18nProvider>
      <LoopTriggerEditor data={data} triggerType="issue" config={{ event: 'status' }} onChange={onChange} {...current}/>
    </I18nProvider>
  )
  const view = render(editor(props))
  return { onChange, view, rerender: (patch: typeof props) => view.rerender(editor({ ...props, ...patch })) }
}

const monday = { startDate: '2027-01-04', interval: 2, time: '07:00', timezone: 'UTC' }

// nextLoopRun in api/cmd/server/loop_runtime.go walks selected weekdays for a
// daily schedule. Without weekdays it steps by the interval from the start.
function nextDailyRun(config: typeof monday & { unit: string; weekdays?: string[] }) {
  expect(config.unit).toBe('day')
  const next = new Date(`${config.startDate}T${config.time}:00Z`)
  if (config.weekdays?.length) {
    for (let offset = 1; offset <= 7; offset++) {
      next.setUTCDate(next.getUTCDate() + 1)
      if (config.weekdays.includes(WEEKDAYS[next.getUTCDay()].id)) return next.toISOString()
    }
    throw new Error('No matching weekday')
  }
  next.setUTCDate(next.getUTCDate() + config.interval)
  return next.toISOString()
}

function editMondaySchedule() {
  const user = userEvent.setup()
  const { onChange, view, rerender } = renderTrigger({ triggerType: 'schedule', config: { ...monday, unit: 'week', weekdays: ['mon'] } })
  return {
    view,
    async changeUnit(name: string) {
      await user.click(screen.getByRole('combobox', { name: 'Interval unit' }))
      await user.click(await screen.findByRole('option', { name }))
      const [type, config] = onChange.mock.lastCall!
      expect(type).toBe('schedule')
      rerender({ config })
      return JSON.parse(JSON.stringify(config))
    },
  }
}

describe('LoopTriggerEditor', () => {
  it('shows the whole trigger in one dropdown', () => {
    const { view } = renderTrigger()
    const sentence = view.container.querySelector('.loops-trigger-sentence')!
    expect(within(sentence as HTMLElement).getByRole('button', { name: 'Trigger' })).toHaveTextContent("An issue's status changes")
    expect(within(sentence as HTMLElement).queryByRole('button', { name: 'Status' })).toBeNull()
    expect(within(sentence as HTMLElement).getByRole('button', { name: 'Teams' })).toHaveTextContent('Select teams…')
    view.unmount()
    const valued = renderTrigger({ config: { event: 'status', value: 'Done' } })
    expect(screen.getByRole('button', { name: 'Trigger' })).toHaveTextContent("An issue's status is set to Done")
    valued.view.unmount()
    renderTrigger({ config: { event: 'labels', value: 'label-1' } })
    expect(screen.getByRole('button', { name: 'Trigger' })).toHaveTextContent(/^Label .+ is added to an issue$/)
  })

  it('drops the team scope for team loops (the reference app: "An issue is in triage") and keeps the picker for workspace loops', () => {
    const team = renderTrigger({ level: 'team', config: { event: 'triage' } })
    const sentence = team.view.container.querySelector('.loops-trigger-sentence')!
    expect(sentence.textContent).toBe('An issue is in triage')
    expect(within(sentence as HTMLElement).queryByRole('button', { name: 'Teams' })).toBeNull()
    team.view.unmount()
    const readOnly = renderTrigger({ level: 'team', readOnly: true, config: { event: 'status' } })
    expect(readOnly.view.container.querySelector('.loops-trigger-sentence')).not.toHaveTextContent('All teams')
    readOnly.view.unmount()
    const workspace = renderTrigger({ level: 'workspace', config: { event: 'triage' } })
    const scoped = workspace.view.container.querySelector('.loops-trigger-sentence')!
    expect(scoped).toHaveTextContent('An issue is in triagein')
    expect(within(scoped as HTMLElement).getByRole('button', { name: 'Teams' })).toHaveTextContent('Select teams…')
  })

  it('renders the triage template trigger with its filter chip', () => {
    const { view } = renderTrigger({ config: { event: 'triage', filters: [{ field: 'assignee', operator: 'is', value: null }] } })
    const sentence = view.container.querySelector('.loops-trigger-sentence')!
    expect(sentence).toHaveTextContent('An issue is in triage')
    const chip = view.container.querySelector('.loops-filter-chip-row')!
    expect(chip).toHaveTextContent('Assignee')
    expect(chip).toHaveTextContent('is')
    expect(chip).toHaveTextContent('No assignee')
    expect(screen.getByRole('button', { name: 'Add filter' })).toBeVisible()
  })

  it('toggles the filter operator and removes filters', async () => {
    const user = userEvent.setup()
    const { onChange } = renderTrigger({ config: { event: 'created', filters: [{ field: 'assignee', operator: 'is', value: null }] } })
    await user.click(screen.getByRole('button', { name: 'is' }))
    expect(onChange).toHaveBeenLastCalledWith('issue', expect.objectContaining({ filters: [{ field: 'assignee', operator: 'isNot', value: null }] }))
    await user.click(screen.getByRole('button', { name: 'Remove filter' }))
    expect(onChange).toHaveBeenLastCalledWith('issue', expect.objectContaining({ filters: [] }))
  })

  it('picks Issue ▸ Status ▸ Triage from the trigger type menu', async () => {
    const user = userEvent.setup()
    const { onChange } = renderTrigger({ triggerType: 'schedule', config: { startDate: '2026-09-29', interval: 1, unit: 'day', time: '07:00' } })
    expect(screen.getByRole('button', { name: 'Trigger' })).toHaveTextContent('Schedule')
    await user.click(screen.getByRole('button', { name: 'Trigger' }))
    const menu = await screen.findByRole('menu')
    expect(within(menu).getByRole('menuitem', { name: 'Schedule' })).toBeVisible()
    for (const name of ['Project', 'Initiative', 'Release', 'Team']) expect(within(menu).getByRole('menuitem', { name })).toBeVisible()
    await user.click(within(menu).getByRole('menuitem', { name: 'Issue' }))
    await user.keyboard('{ArrowRight}')
    expect(await screen.findByPlaceholderText('Filter…')).toBeVisible()
    for (const name of ['Created', 'Is in triage', 'Property updated', 'Priority', 'Assignee', 'Agent', 'Labels', 'New comment', 'New customer request']) expect(screen.getByRole('menuitem', { name })).toBeVisible()
    screen.getByRole('menuitem', { name: 'Status' }).focus()
    await user.keyboard('{ArrowRight}')
    expect(await screen.findByText('Set to…')).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Any status' })).toBeVisible()
    screen.getByRole('menuitem', { name: 'Triage' }).focus()
    await user.keyboard('{Enter}')
    expect(onChange).toHaveBeenCalledWith('issue', { event: 'triage', teamIds: undefined, filters: undefined })
  })

  it('keeps a daily schedule compact and preserves explicitly selected weekdays', () => {
    const daily = { startDate: '2026-09-29', interval: 1, unit: 'day', time: '07:00' }
    const { view } = renderTrigger({ triggerType: 'schedule', config: daily })
    expect(screen.queryByRole('group', { name: 'Weekdays' })).toBeNull()
    expect(view.container.querySelector('.loops-trigger-type')).toContainElement(screen.getByRole('button', { name: 'Trigger' }))
    view.unmount()
    renderTrigger({ triggerType: 'schedule', config: { ...daily, weekdays: ['mon', 'fri'] } })
    expect(within(screen.getByRole('group', { name: 'Weekdays' })).getByRole('button', { name: 'Fr' })).toHaveAttribute('aria-pressed', 'true')
  })

  it('switches from every other Monday to every two days and runs next on Wednesday', async ({ onTestFinished }) => {
    const editor = editMondaySchedule()
    const saved = await editor.changeUnit('days')
    expect.soft(nextDailyRun(saved)).toBe('2027-01-06T07:00:00.000Z')
    expect.soft(saved).toEqual({ ...monday, unit: 'day' })
    expect.soft(screen.queryByRole('group', { name: 'Weekdays' })).toBeNull()
    expect(screen.getByRole('spinbutton', { name: 'Interval' })).toHaveValue(2)
    expect(screen.getByRole('combobox', { name: 'Interval unit' })).toHaveTextContent('days')
    editor.view.unmount()

    const summary = { triggerType: 'schedule', config: saved, readOnly: true } as const
    const english = renderTrigger(summary)
    expect(english.view.container).toHaveTextContent('every2daysat7AM')
    english.view.unmount()
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    expect(renderTrigger(summary).view.container).toHaveTextContent('从 2027 年 1 月 4 日起，每 2 天 07:00')
  })

  it.each(['day', 'hour', 'month'])('keeps the interval and clears weekday choices through %s and back to weeks', async unit => {
    const editor = editMondaySchedule()
    expect(await editor.changeUnit(`${unit}s`)).toEqual({ ...monday, unit })
    expect(screen.getByRole('spinbutton', { name: 'Interval' })).toHaveValue(2)
    expect(screen.getByRole('combobox', { name: 'Interval unit' })).toHaveTextContent(`${unit}s`)
    expect(screen.queryByRole('group', { name: 'Weekdays' })).toBeNull()
    expect(await editor.changeUnit('weeks')).toEqual({ ...monday, unit: 'week' })
    expect(within(screen.getByRole('group', { name: 'Weekdays' })).getByRole('button', { name: 'Mo' })).toHaveAttribute('aria-pressed', 'false')
  })

  it.for([1, 2])('shows saved daily Mondays at interval %i in both languages without rewriting the schedule', (interval, { onTestFinished }) => {
    const config = { ...monday, interval, unit: 'day', weekdays: ['mon'] }
    const original = structuredClone(config)
    const { view, onChange, rerender } = renderTrigger({ triggerType: 'schedule', config })
    expect(screen.getByRole('button', { name: 'Mo' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.queryByRole('spinbutton')).toBeNull()
    rerender({ readOnly: true })
    expect.soft(view.container).toHaveTextContent('every weekat7AMOnMo')
    expect(onChange).not.toHaveBeenCalled()
    view.unmount()

    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const chinese = renderTrigger({ triggerType: 'schedule', config, readOnly: true })
    expect.soft(chinese.view.container).toHaveTextContent('从 2027 年 1 月 4 日起，每周一 07:00')
    expect(chinese.onChange).not.toHaveBeenCalled()
    expect(config).toEqual(original)
    expect(nextDailyRun(config)).toBe('2027-01-11T07:00:00.000Z')
  })

  it('matches saved weekday codes case-insensitively without editing them', () => {
    const config = { ...monday, unit: 'day', weekdays: ['Mon'] }
    const { onChange, view, rerender } = renderTrigger({ triggerType: 'schedule', config })
    expect.soft(screen.getByRole('button', { name: 'Mo' })).toHaveAttribute('aria-pressed', 'true')
    rerender({ readOnly: true })
    expect.soft(view.container).toHaveTextContent('every weekat7AMOnMo')
    expect.soft(triggerSummary({ triggerType: 'schedule', triggerConfig: config }, translateToChinese)).toBe('每周 · 周一')
    expect(onChange).not.toHaveBeenCalled()
    expect(config.weekdays).toEqual(['Mon'])
  })

  it('renders the schedule row with 12-hour times and weekly day chips', async () => {
    const user = userEvent.setup()
    const { onChange, view } = renderTrigger({ triggerType: 'schedule', config: { startDate: '2026-09-29', interval: 1, unit: 'week', time: '07:00', weekdays: ['mon'] } })
    const sentence = view.container.querySelector('.loops-trigger-sentence')!
    expect(sentence).toHaveTextContent('Starting')
    expect(screen.getByRole('button', { name: 'Start date' })).toHaveTextContent('09/29/2026')
    expect(screen.getByRole('spinbutton', { name: 'Interval' })).toHaveValue(1)
    expect(screen.getByRole('combobox', { name: 'Time' })).toHaveTextContent('7AM')
    const days = screen.getByRole('group', { name: 'Weekdays' })
    expect(within(days).getAllByRole('button').map(button => button.textContent)).toEqual(['Su', 'Mo', 'Tu', 'We', 'Th', 'Fr', 'Sa'])
    expect(within(days).getByRole('button', { name: 'Mo' })).toHaveAttribute('aria-pressed', 'true')
    await user.click(within(days).getByRole('button', { name: 'Fr' }))
    expect(onChange).toHaveBeenLastCalledWith('schedule', expect.objectContaining({ weekdays: ['mon', 'fri'] }))
  })

  it('keeps Cycle out of the trigger menu for new loops', async () => {
    const user = userEvent.setup()
    renderTrigger({ triggerType: 'schedule', config: { startDate: '2026-09-29', interval: 1, unit: 'day', time: '07:00' } })
    await user.click(screen.getByRole('button', { name: 'Trigger' }))
    const menu = await screen.findByRole('menu')
    expect(within(menu).queryByRole('menuitem', { name: 'Cycle' })).toBeNull()
  })

  it('renders and edits an existing cycle loop', async () => {
    const user = userEvent.setup()
    const { onChange, view } = renderTrigger({ triggerType: 'cycle', config: { event: 'started', teamIds: ['team-1'] } })
    const sentence = view.container.querySelector('.loops-trigger-sentence')!
    expect(sentence).toHaveTextContent('A cycle starts')
    await user.click(screen.getByRole('button', { name: 'Trigger' }))
    const menu = await screen.findByRole('menu')
    await user.click(within(menu).getByRole('menuitem', { name: 'Cycle' }))
    await user.keyboard('{ArrowRight}')
    ;(await screen.findByRole('menuitem', { name: 'Completed' })).focus()
    await user.keyboard('{Enter}')
    expect(onChange).toHaveBeenLastCalledWith('cycle', { event: 'completed', teamIds: ['team-1'] })
  })

  it('renders a read-only cycle trigger', () => {
    const { view } = renderTrigger({ readOnly: true, onChange: undefined, triggerType: 'cycle', config: { event: 'completed' } })
    expect(view.container.querySelector('.loops-trigger-sentence')).toHaveTextContent('A cycle is completedinAll teams')
  })

  it('renders a read-only summary for the loop page', () => {
    const { view } = renderTrigger({ readOnly: true, onChange: undefined, config: { event: 'status', value: 'Done', teamIds: ['team-1'] } })
    expect(view.container.querySelector('.loops-trigger-sentence')).toHaveTextContent("An issue's status is set to DoneinTest team")
    expect(screen.queryByRole('button')).toBeNull()
  })
})

describe('loop model', () => {
  it('formats the reference app schedule values', () => {
    expect(formatTime12('07:00')).toBe('7AM')
    expect(formatTime12('13:30')).toBe('1:30PM')
    expect(formatTime12('00:00')).toBe('12AM')
    expect(formatScheduleDate('2026-09-29')).toBe('09/29/2026')
  })

  it('summarizes triggers for the list', () => {
    expect(triggerSummary({ triggerType: 'issue', triggerConfig: { event: 'triage' } })).toBe('Triage')
    expect(triggerSummary({ triggerType: 'issue', triggerConfig: { action: 'created' } })).toBe('Issue created')
    expect(triggerSummary({ triggerType: 'schedule', triggerConfig: { unit: 'week', interval: 1 } })).toBe('Weekly')
    expect(triggerSummary({ triggerType: 'schedule', triggerConfig: { unit: 'day', interval: 3 } })).toBe('Every 3 days')
    expect(triggerSummary({ triggerType: 'project', triggerConfig: { event: 'update' } })).toBe('New project update')
  })

  it('lists the selected days for daily schedules regardless of interval', () => {
    const loop = { triggerType: 'schedule' as const, triggerConfig: { ...monday, unit: 'day', weekdays: ['mon', 'fri'] } }
    expect.soft(triggerSummary(loop)).toBe('Weekly · Mo · Fr')
    expect.soft(triggerSummary(loop, translateToChinese)).toBe('每周 · 周一 · 周五')
    loop.triggerConfig.weekdays = ['mon', 'tue', 'wed', 'thu', 'fri']
    expect(triggerSummary(loop)).toBe('Every weekday')
  })

  it('formats relative times', () => {
    const now = Date.parse('2026-09-29T12:00:00Z')
    expect(relativeTime('2026-09-29T11:59:30Z', now)).toBe('just now')
    expect(relativeTime('2026-09-29T11:00:00Z', now)).toBe('1h ago')
    expect(relativeTime('2026-09-28T11:00:00Z', now)).toBe('Yesterday')
  })

  it('formats the reference app compact ages for the loops list', () => {
    const now = Date.parse('2026-09-29T12:00:00Z')
    expect(compactAge('2026-09-29T11:59:30Z', now)).toBe('1m')
    expect(compactAge('2026-09-28T21:00:00Z', now)).toBe('15h')
    expect(compactAge('2026-09-26T12:00:00Z', now)).toBe('3d')
    expect(compactAge('2026-06-29T12:00:00Z', now)).toBe('3mo')
  })
})

it('shows schedule times in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  renderTrigger({ triggerType: 'schedule', config: { interval: 1, unit: 'day', time: '23:00' } })
  expect(screen.getByRole('combobox', { name: '时间' })).toHaveTextContent('23:00')
})

it('uses the Chinese schedule date and calendar headings', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const { view } = renderTrigger({ triggerType: 'schedule', config: { startDate: '2027-01-04', unit: 'week', weekdays: ['mon'] } })
  const button = view.container.querySelector('.loops-date-control')!
  expect.soft(button).toHaveTextContent('2027 年 1 月 4 日')
  await userEvent.click(button)
  expect(document.querySelector('.date-time-weekdays')).toHaveTextContent(/^[日一二三四五六]{7}$/)
})

it('localizes built-in workflow names in loop sentences', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const data = makeBootstrap({ states: [{ id: 'todo', name: 'Todo', type: 'unstarted', position: 0, color: '#888' }] })
  const { view } = renderTrigger({ data, readOnly: true, config: { event: 'status', value: 'Todo' } })
  expect(view.container.querySelector('.loops-trigger-sentence')).toHaveTextContent('待办')
})
