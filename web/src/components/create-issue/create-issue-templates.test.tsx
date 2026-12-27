import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { BootstrapData, Draft, Issue, IssueTemplate } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchIssueSuggestionPreview: vi.fn(), createDraft: vi.fn(), updateDraft: vi.fn(), deleteDraft: vi.fn(), listIssueRecords: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api, realtimeClientId: () => 'create-issue-templates-test' }))

import { Shell } from '@/components/settings/mention-field-shell'
import { stubEditorDom } from '@/components/settings/mention-field-test-kit'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import { CreateIssueDialog, type CreateIssueDialogProps } from './create-issue-dialog'

const template = (over: Partial<IssueTemplate>) => ({ id: 'tpl', name: 'Template', priority: 0, labelIds: [], creator: viewer, createdAt: '', updatedAt: '', templateType: 'standard', ...over }) as IssueTemplate
const bug = template({ id: 'bug', name: 'Bug report', title: 'Bug: ', priority: 2, scope: 'workspace' })
const teamForm = template({ id: 'form', name: 'Support request', scope: undefined, teamId: 'team-1', templateType: 'customForm', formFields: [
  { id: 'f-steps', type: 'text', label: 'Repro steps', required: true },
  { id: 'f-help', type: 'instructions', label: 'Instructions', description: 'Tell us what you saw.', required: false },
  { id: 'f-platform', type: 'dropdown', label: 'Platform', required: false, options: ['Web', 'iOS'] },
  { id: 'f-title', type: 'title', label: 'Title', required: true },
] })

/** Wait for editor initialization and drain the composer's queued focus frames before opening a menu. */
const settle = async () => {
  await waitFor(() => expect(screen.getByLabelText('Issue title')).toHaveFocus())
  await act(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))))
}

function mount(templates: IssueTemplate[], props: Partial<CreateIssueDialogProps> = {}, drafts: Draft[] = []) {
  const data = makeBootstrap({ issueTemplates: templates, drafts, teamSettings: {}, cycleSettings: {}, teamMembers: [] } as unknown as Partial<BootstrapData>)
  const onCreate = vi.fn().mockResolvedValue(makeIssue() as Issue)
  const dialog = (data: BootstrapData) => <Shell data={data}><CreateIssueDialog open data={data} initialTeamId="team-1" onOpenChange={vi.fn()} onCreate={onCreate} {...props}/></Shell>
  const view = render(dialog(data))
  return { onCreate, unmount: view.unmount, refresh: (issueTemplates: IssueTemplate[]) => view.rerender(dialog({ ...data, issueTemplates })) }
}

beforeEach(() => {
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  for (const mock of Object.values(api)) mock.mockReset()
  api.fetchIssueSuggestionPreview.mockResolvedValue({ suggestions: [] })
  api.listIssueRecords.mockResolvedValue({ items: [], hasMore: false, total: 0 })
  stubEditorDom()
})
afterEach(() => { vi.unstubAllGlobals() })

describe('new issue: create from a template', () => {
  it.each(['server', 'local'])('restores answers from a %s draft', async source => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const form = template({ ...teamForm, formFields: [...teamForm.formFields!,
      { id: 'devices', type: 'checkboxes', label: 'Devices', required: false, options: ['Phone', 'Tablet', 'Laptop'] },
    ] })
    const onOpenChange = vi.fn()
    const drafts: Draft[] = []
    if (source === 'local') api.createDraft.mockRejectedValue(new Error('Offline'))
    else api.createDraft.mockImplementation(async input => {
      const saved = { ...JSON.parse(JSON.stringify(input)), id: 'saved', userId: viewer.id }
      drafts.push(saved)
      return saved
    })
    const view = mount([form], { onOpenChange })
    await settle()
    await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
    await user.click(await screen.findByRole('option', { name: /Support request/, hidden: true }))
    await user.type(screen.getByLabelText(/^Title/), 'Crash')
    await user.type(screen.getByLabelText(/Repro steps/), 'Open the page')
    await user.selectOptions(screen.getByLabelText('Platform'), 'Web')
    await user.click(screen.getByLabelText('Phone'))
    await user.click(screen.getByLabelText('Laptop'))
    await user.click(screen.getByRole('button', { name: 'Save draft' }))
    if (source === 'local') await screen.findByText('Offline')
    else await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    view.unmount()

    const changed = template({ ...form, formFields: [
      ...form.formFields!.filter(field => field.id !== 'f-platform').map(field =>
        field.id === 'devices' ? { ...field, options: ['Phone', 'Tablet'] } : field),
      { id: 'new', type: 'text', label: 'Platform', required: false },
    ] })
    const { onCreate } = mount([changed], { draftId: source === 'local' ? 'local:team-1' : 'saved' }, drafts)
    expect(await screen.findByLabelText(/^Title/)).toHaveValue('Crash')
    expect(screen.getByLabelText(/Repro steps/)).toHaveValue('Open the page')
    expect(screen.getByLabelText('Phone')).toBeChecked()
    expect(screen.getByLabelText('Tablet')).not.toBeChecked()
    expect(screen.getByLabelText('Platform')).toHaveValue('')
    expect(api.createDraft.mock.calls[0][0]).toMatchObject({
      body: '', metadata: { formValues: { 'f-steps': 'Open the page', 'f-platform': 'Web', devices: ['Phone', 'Laptop'] } },
    })
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalledOnce())
    expect(onCreate.mock.calls[0][0].description).toBe('**Repro steps**\nOpen the page\n\nTell us what you saw.\n\n**Devices**\n- Phone')
  })

  it.each([true, false])('preserves a text answer after a date field change until edited (edit %s)', async edit => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const key = `flow:issue-draft:${viewer.id}:workspace:workspace-1:team-1`
    const answer = 'After lunch'
    const form = template({ ...teamForm, formFields: [...teamForm.formFields!,
      { id: 'when', type: 'date', label: 'When', required: false },
    ] })
    localStorage.setItem(key, JSON.stringify({ title: 'Crash', teamId: 'team-1', templateId: form.id,
      formValues: { 'f-steps': 'Open', when: answer } }))
    const { onCreate } = mount([form], { draftId: 'local:team-1' })
    const date = await screen.findByLabelText('When')
    expect(date).toHaveValue('')
    const saved = () => JSON.parse(localStorage.getItem(key)!).formValues
    await waitFor(() => expect(JSON.parse(localStorage.getItem(key)!).updatedAt).toBeDefined())
    expect(saved().when).toBe(answer)
    await user.type(screen.getByLabelText(/Repro steps/), ' page')
    await waitFor(() => expect(saved()['f-steps']).toBe('Open page'))
    expect(saved().when).toBe(answer)
    if (edit) {
      await user.type(date, '2027-01-03')
      await waitFor(() => expect(saved().when).toBe('2027-01-03'))
    }
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalledOnce())
    expect(onCreate.mock.calls[0][0].description).toBe('**Repro steps**\nOpen page\n\nTell us what you saw.' + (edit ? '\n\n**When**\n2027-01-03' : ''))
  })

  it('explicitly clears the last answer when resaving an issue draft', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const draft = {
      id: 'saved', userId: viewer.id, type: 'issue', title: 'Crash', body: '', createdAt: '', updatedAt: '',
      metadata: { templateId: teamForm.id, formValues: { 'f-steps': 'Open' } },
    }
    api.updateDraft.mockResolvedValue(draft)
    mount([teamForm], { draftId: draft.id }, [draft])
    await user.clear(await screen.findByLabelText(/Repro steps/))
    await user.click(screen.getByRole('button', { name: 'Close' }))
    await waitFor(() => expect(api.updateDraft).toHaveBeenCalledOnce())
    expect(api.updateDraft.mock.calls[0][1].metadata.formValues).toBeNull()
  })

  it('resaves only current answers', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const draft = {
      id: 'saved', userId: viewer.id, type: 'issue', title: 'Crash', body: '', createdAt: '', updatedAt: '',
      metadata: { templateId: teamForm.id, formValues: { 'f-steps': 'Open', 'f-platform': 'Web', removed: 'Old answer' } },
    }
    api.updateDraft.mockResolvedValue(draft)
    const view = mount([bug], { draftId: draft.id, initialTemplateId: bug.id }, [draft])
    await settle()
    view.refresh([bug, teamForm])
    expect(await screen.findByLabelText('Platform')).toHaveValue('Web')
    await user.type(screen.getByLabelText(/Repro steps/), ' again')
    await user.click(screen.getByRole('button', { name: 'Close' }))
    await waitFor(() => expect(api.updateDraft).toHaveBeenCalledOnce())
    expect(api.updateDraft.mock.calls[0][1].metadata.formValues).toEqual({ 'f-steps': 'Open again', 'f-platform': 'Web' })
  })

  it('saves a new answer alongside an unopened team draft', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const prefix = `flow:issue-draft:${viewer.id}:workspace:workspace-1:`
    const original = JSON.stringify({ teamId: 'team-1', templateId: teamForm.id, formValues: { 'f-steps': 'First' } })
    localStorage.setItem(prefix + 'team-1', original)
    const view = mount([teamForm])
    await settle()
    await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
    await user.click(await screen.findByRole('option', { name: /Support request/, hidden: true }))
    await user.type(screen.getByLabelText(/Repro steps/), 'Second')
    view.unmount()
    expect(localStorage.getItem(prefix + 'team-1')).toBe(original)
    const extra = Object.keys(localStorage).find(key => key.startsWith(prefix + 'extra:'))
    expect(localStorage.getItem(extra!)).toContain('Second')
  })

  it('saves answers without a title', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const view = mount([teamForm])
    await settle()
    await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
    await user.click(await screen.findByRole('option', { name: /Support request/, hidden: true }))
    await user.type(screen.getByLabelText(/Repro steps/), 'Private reply')
    expect(screen.queryByRole('button', { name: 'Save draft' })).toBeInTheDocument()
    view.unmount()
    mount([teamForm], { draftId: 'local:team-1' })
    expect(await screen.findByLabelText(/Repro steps/)).toHaveValue('Private reply')
    expect(screen.getByLabelText(/^Title/)).toHaveValue('')
  })

  it('keeps an edited description on template refresh', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const initial = { ...bug, body: 'Starting text' }
    const view = mount([initial], { initialTemplateId: initial.id })
    await settle()
    const editor = await screen.findByLabelText('Issue description')
    expect(editor).toHaveTextContent('Starting text')
    await user.click(editor)
    await user.keyboard('My edit')
    expect(editor).toHaveTextContent('My edit')
    view.refresh([{ ...initial, body: 'New template text' }])
    expect(screen.getByLabelText('Issue description')).toHaveTextContent('My edit')
  })

  it('shows a Template chip next to the team and applies the chosen template', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount([bug])
    await settle()
    await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
    await user.click(await screen.findByRole('option', { name: /Bug report/, hidden: true }))
    expect(screen.getByRole('combobox', { name: 'Choose a template' })).toHaveTextContent('Bug report')
    await waitFor(() => expect(screen.getByLabelText('Issue title')).toHaveTextContent('Bug:'))
    await user.click(screen.getByLabelText('Issue title'))
    await user.keyboard('crash on save')
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    expect(onCreate.mock.calls[0][0]).toMatchObject({ templateId: 'bug', priority: 2, teamId: 'team-1' })
    expect(onCreate.mock.calls[0][0].title).toContain('crash on save')
  })

  it('hides the chip when no template applies to the team', () => {
    mount([template({ id: 'other', name: 'Other team', scope: undefined, teamId: 'team-2' })])
    expect(screen.queryByRole('combobox', { name: 'Choose a template' })).not.toBeInTheDocument()
  })

  it('fills a form template: required fields block creation, answers become the description', async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 })
    const { onCreate } = mount([teamForm])
    await settle()
    await user.click(screen.getByRole('combobox', { name: 'Choose a template' }))
    await user.click(await screen.findByRole('option', { name: /Support request/, hidden: true }))
    expect(await screen.findByLabelText(/Repro steps/)).toBeInTheDocument()
    expect(screen.getByText('Tell us what you saw.')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    expect(onCreate).not.toHaveBeenCalled()
    expect(screen.getByText('Fill in the required fields')).toBeInTheDocument()
    await user.type(screen.getByLabelText(/Repro steps/), 'Open the page')
    await user.selectOptions(screen.getByLabelText('Platform'), 'iOS')
    await user.type(screen.getByLabelText(/^Title/), 'Crash')
    await user.click(screen.getByRole('button', { name: 'Create issue' }))
    await waitFor(() => expect(onCreate).toHaveBeenCalled())
    const input = onCreate.mock.calls[0][0]
    expect(input.templateId).toBe('form')
    expect(input.description).toBe('**Repro steps**\nOpen the page\n\nTell us what you saw.\n\n**Platform**\niOS')
  })
})
