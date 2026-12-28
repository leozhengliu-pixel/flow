import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { deriveResourceCounts } from '@/lib/resource-counts'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap } from '@/test/fixtures'
import type { IssueLabel } from '@/types/flow'
import * as api from '@/lib/api'
import { CyclePicker, LabelPicker } from './label-project-pickers'

const existing = { id: 'label-1', name: 'Improvement', color: '#4cb782', resourceType: 'issue' } as IssueLabel

it('loads progress for an unassigned issue when the cycle menu opens', async () => {
  const data = makeBootstrap({ issueCollectionPaged: true })
  const { team, createdAt, updatedAt } = data.issues[0]
  data.cycles = [{ id: 'current', number: 1, name: 'Sprint', description: '', teamId: team.id, status: 'current',
    startsAt: createdAt, endsAt: updatedAt, capacity: 4, favorite: false, resources: [], createdAt, updatedAt }]
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async query => ({
    groups: [{ value: 'current', count: query.filter ? 1 : 4 }],
  }))
  try {
    const user = userEvent.setup()
    render(<I18nProvider><CyclePicker teamId={team.id} data={data} cycles={data.cycles} onChange={vi.fn()} /></I18nProvider>)
    expect(groups).not.toHaveBeenCalled()
    await user.click(screen.getByRole('combobox', { name: 'Add to cycle' }))
    const menu = await screen.findByRole('dialog')
    await waitFor(() => expect(parseFloat(menu.querySelector('.cycle-progress-icon__value')!.getAttribute('stroke-dashoffset')!)).toBeCloseTo(30.095, 2))
    expect(groups).toHaveBeenCalledTimes(2)
  } finally { groups.mockRestore() }
})

describe('LabelPicker selected label preview', () => {
  it('shows a counted zero but hides an unverified zero on an issue label', async () => {
    const user = userEvent.setup()
    const data = deriveResourceCounts(makeBootstrap({ issues: [], labels: [existing] }))
    const picker = (paged: boolean) => <WorkspaceStoreProvider data={{ ...data, issueCollectionPaged: paged }} account={null} session={null}>
      <I18nProvider><LabelPicker labels={data.labels} onToggle={vi.fn()} value={[existing]}/></I18nProvider>
    </WorkspaceStoreProvider>
    const view = render(picker(false))
    await user.hover(screen.getByRole('button', { name: 'Change or add labels. Improvement selected' }))
    const preview = await screen.findByRole('tooltip')
    expect(preview).toHaveTextContent('0 labeled issues')
    view.rerender(picker(true))
    expect(preview).not.toHaveTextContent('labeled issue')
  })

  it('uses the current workspace directory even when the picker options are filtered', async () => {
    const user = userEvent.setup()
    const picker = (labels: IssueLabel[]) => <WorkspaceStoreProvider data={makeBootstrap({ labels })} account={null} session={null}>
      <I18nProvider><LabelPicker labels={[]} onToggle={vi.fn()} value={[existing]}/></I18nProvider>
    </WorkspaceStoreProvider>
    const view = render(picker([{ ...existing, issueCount: 5 }]))
    await user.hover(screen.getByRole('button', { name: 'Change or add labels. Improvement selected' }))
    const preview = await screen.findByRole('tooltip')
    expect(preview).toHaveTextContent('5 labeled issues')
    view.rerender(picker([]))
    expect(preview).not.toHaveTextContent('labeled issue')
  })

  it('shows only a known positive issue count from the directory', async () => {
    const user = userEvent.setup()
    const value = [{ ...existing, issueCount: 8 }]
    const picker = (labels: IssueLabel[]) => <I18nProvider><LabelPicker labels={labels} onToggle={vi.fn()} value={value}/></I18nProvider>
    const view = render(picker([{ ...existing, issueCount: 3 }]))
    await user.hover(screen.getByRole('button', { name: 'Change or add labels. Improvement selected' }))
    const preview = await screen.findByRole('tooltip')
    expect(preview).toHaveTextContent('3 labeled issues')
    for (const labels of [[{ ...existing, issueCount: 0 }], [existing], []]) {
      view.rerender(picker(labels))
      expect(preview).toHaveTextContent('Improvement')
      expect(preview).not.toHaveTextContent('labeled issue')
    }
  })
})

describe('LabelPicker create command', () => {
  it('offers a create item when the query matches no label', async () => {
    const user = userEvent.setup()
    const onCreate = vi.fn().mockResolvedValue(undefined)
    render(<I18nProvider><LabelPicker labels={[existing]} onCreate={onCreate} onToggle={vi.fn()} value={[]}/></I18nProvider>)

    expect(screen.getByRole('button', { name: 'Add labels' })).toHaveAttribute('data-property', 'labels')
    await user.click(screen.getByRole('button', { name: 'Add labels' }))
    const dialog = await screen.findByRole('dialog', { name: 'Change Labels' })
    await user.type(within(dialog).getByRole('textbox'), 'test')
    const create = await within(dialog).findByRole('option', { name: /Create new workspace label.*test/ })
    expect(within(dialog).queryByText('No results')).not.toBeInTheDocument()
    await user.click(create)
    await waitFor(() => expect(onCreate).toHaveBeenCalledWith('test'))
  })

  it('does not show create when the typed name already exists', async () => {
    const user = userEvent.setup()
    render(<I18nProvider><LabelPicker labels={[existing]} onCreate={vi.fn()} onToggle={vi.fn()} value={[]}/></I18nProvider>)

    await user.click(screen.getByRole('button', { name: 'Add labels' }))
    const dialog = await screen.findByRole('dialog', { name: 'Change Labels' })
    await user.type(within(dialog).getByRole('textbox'), 'Improvement')
    expect(within(dialog).queryByRole('option', { name: /Create new workspace label/ })).not.toBeInTheDocument()
  })
})

describe('LabelPicker headings', () => {
  const labels = [{ id: 'bug', name: 'Bug', color: '#eb5757', resourceType: 'issue', issueCount: 3 }, { id: 'feature', name: 'Feature', color: '#bb87fc', resourceType: 'issue', issueCount: 0 }, existing] as IssueLabel[]
  const open = async () => {
    const user = userEvent.setup()
    return { user, ...await (async () => { await user.click(screen.getByRole('button', { name: 'Add labels' })); return { dialog: await screen.findByRole('dialog', { name: 'Change Labels' }) } })() }
  }

  it('shows zero for an unused label in the menu preview', async () => {
    render(<I18nProvider><LabelPicker labels={labels} onToggle={vi.fn()} value={[]}/></I18nProvider>)
    const { user, dialog } = await open()
    await user.hover(within(dialog).getByRole('option', { name: 'Feature' }))
    expect(await screen.findByRole('tooltip')).toHaveTextContent('0 labeled issues')
  })

  it('lists used labels under Frequently used and the rest under Workspace labels', async () => {
    render(<I18nProvider><LabelPicker labels={labels} onToggle={vi.fn()} value={[]}/></I18nProvider>)
    const { dialog } = await open()
    expect([...dialog.querySelectorAll('.property-command-group')].map(item => item.textContent)).toEqual(['Frequently used', 'Workspace labels'])
  })

  it('shows only Workspace labels when nothing is used', async () => {
    render(<I18nProvider><LabelPicker labels={labels.map(label => ({ ...label, issueCount: 0 }))} onToggle={vi.fn()} value={[]}/></I18nProvider>)
    const { dialog } = await open()
    expect([...dialog.querySelectorAll('.property-command-group')].map(item => item.textContent)).toEqual(['Workspace labels'])
  })

  it('lists selected labels first without a heading, then Workspace labels', async () => {
    render(<I18nProvider><LabelPicker labels={labels} onToggle={vi.fn()} value={[labels[0]]}/></I18nProvider>)
    const { dialog } = await open()
    expect([...dialog.querySelectorAll('.property-command-group')].map(item => item.textContent)).toEqual(['Workspace labels'])
    expect(within(dialog).getAllByRole('option')[0]).toHaveTextContent('Bug')
  })

  it('drops the headings while searching', async () => {
    render(<I18nProvider><LabelPicker labels={labels} onToggle={vi.fn()} value={[]}/></I18nProvider>)
    const { user, dialog } = await open()
    await user.type(within(dialog).getByRole('textbox'), 'Fea')
    expect(dialog.querySelectorAll('.property-command-group')).toHaveLength(0)
  })
})
