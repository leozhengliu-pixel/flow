import { render, screen, waitFor, within } from '@testing-library/react'
import type { ReactElement } from 'react'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { TriageIntelligenceSuggestions } from './triage-intelligence-suggestions'
import { makeBootstrap, makeIssue, project, viewer } from '@/test/fixtures'
import type { BootstrapData, Issue, IssueSuggestion } from '@/types/flow'

const mocks = vi.hoisted(() => ({
  acceptIssueSuggestion: vi.fn(),
  createRelation: vi.fn(),
  dismissIssueSuggestion: vi.fn(),
  fetchIssueRecord: vi.fn(),
  fetchIssueSuggestions: vi.fn(),
  refreshIssueSuggestions: vi.fn(),
}))

vi.mock('@/lib/api', () => mocks)
const renderCard = (node: ReactElement) => render(<I18nProvider><TooltipProvider>{node}</TooltipProvider></I18nProvider>)

class TestResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

const GENERATED = '2026-09-13T01:00:00.000Z'
const backlogState = { id: 'state-backlog', name: 'Backlog', color: '#777', type: 'backlog', position: 0 } as Issue['state']

function triageIssue(overrides: Partial<Issue> = {}) {
  return makeIssue({ id: 'issue-triage', identifier: 'TST-20', title: 'Vehicle marketplace preview', state: backlogState, triagedAt: undefined, ...overrides })
}

function suggestion(overrides: Partial<IssueSuggestion>): IssueSuggestion {
  return {
    id: 'suggestion-1', issueId: 'issue-triage', type: 'assignee', state: 'active', stateChangedAt: GENERATED,
    metadata: { rank: 1 }, createdAt: GENERATED, updatedAt: GENERATED, ...overrides,
  }
}

function bootstrap(issues: Issue[], overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    issues,
    teamSettings: { 'team-1': { triageEnabled: true } } as never,
    workspaceSettings: { featureFlags: { 'triage-intelligence': true } } as never,
    ...overrides,
  })
}

function respond(issueId: string, suggestions: IssueSuggestion[], extra: Record<string, unknown> = { suggestionsGeneratedAt: GENERATED }) {
  mocks.fetchIssueSuggestions.mockResolvedValue({ issueId, suggestions, ...extra })
}

describe('TriageIntelligenceSuggestions', () => {
  beforeEach(() => {
    globalThis.ResizeObserver = TestResizeObserver as unknown as typeof ResizeObserver
    vi.clearAllMocks()
    mocks.acceptIssueSuggestion.mockResolvedValue({})
    mocks.dismissIssueSuggestion.mockResolvedValue({})
    mocks.fetchIssueRecord.mockImplementation(async (id: string) => makeIssue({ id }))
    mocks.fetchIssueSuggestions.mockResolvedValue({ issueId: 'issue-triage', suggestions: [] })
    mocks.refreshIssueSuggestions.mockResolvedValue([])
  })

  it('shows the hover card and accepts a property suggestion while the issue read is pending', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const assignee = suggestion({ suggestedUserId: viewer.id, metadata: { rank: 1, score: 0.8, reasons: ['Assigned to a closely related issue.'] } })
    const data = bootstrap([issue], { issueSuggestions: [assignee] })
    respond(issue.id, [assignee])
    mocks.fetchIssueRecord.mockImplementationOnce(() => new Promise(() => {}))

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={data} onIssueUpdated={vi.fn()} />)

    await waitFor(() => expect(mocks.fetchIssueSuggestions).toHaveBeenCalledWith(issue.id, expect.any(AbortSignal)))
    expect(screen.getByText('Triage Intelligence')).toBeInTheDocument()
    expect(screen.getByText('Suggestions')).toBeInTheDocument()
    await user.hover(screen.getByRole('button', { name: 'Assign to user: Viewer' }))
    expect(await screen.findByText('Why this assignee was suggested')).toBeInTheDocument()
    expect(screen.getByText('Assigned to a closely related issue.')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Accept user suggestion' }))
    expect(mocks.acceptIssueSuggestion).toHaveBeenCalledWith(issue.id, assignee.id)
    expect(mocks.fetchIssueRecord).toHaveBeenCalledWith(issue.id, undefined, data.workspace.urlKey)
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Assign to user: Viewer' })).not.toBeInTheDocument())
  })

  it('dismisses a property suggestion from the hover card', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const projectSuggestion = suggestion({ id: 'suggestion-2', type: 'project', suggestedProjectId: project.id, metadata: { rank: 1, reasons: ['Matches the Project one fixture.'] } })
    respond(issue.id, [projectSuggestion])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    await user.click(await screen.findByRole('button', { name: 'Add to project: Project one' }))
    const card = await screen.findByRole('dialog', { name: 'Why this project was suggested' })
    expect(within(card).getByText('Summary')).toBeInTheDocument()
    expect(within(card).getByText('Matches the Project one fixture.')).toBeInTheDocument()
    await user.click(within(card).getByRole('button', { name: 'Dismiss suggestion' }))
    expect(mocks.dismissIssueSuggestion).toHaveBeenCalledWith(issue.id, projectSuggestion.id)
    expect(mocks.acceptIssueSuggestion).not.toHaveBeenCalled()
    await waitFor(() => expect(screen.getByText('No suggestions found')).toBeInTheDocument())
  })

  it('renders project chips with the project colour', async () => {
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    respond(issue.id, [suggestion({ id: 'suggestion-2', type: 'project', suggestedProjectId: project.id })])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    await waitFor(() => expect(screen.getByRole('button', { name: 'Add to project: Project one' }).querySelector('svg')).toHaveStyle({ color: project.color }))
  })

  it('applies a related issue suggestion', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const other = makeIssue({ id: 'issue-other', identifier: 'TST-3', title: 'Import your data' })
    const relatedSuggestion = suggestion({ id: 'suggestion-3', type: 'relatedIssue', suggestedIssueId: other.id })
    respond(issue.id, [relatedSuggestion])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue, other])} />)

    expect(await screen.findByText('Related to')).toBeInTheDocument()
    expect(screen.getByText('TST-3')).toBeInTheDocument()
    expect(screen.getByText('Import your data')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Apply related issue TST-3' }))
    expect(mocks.acceptIssueSuggestion).toHaveBeenCalledWith(issue.id, relatedSuggestion.id)
  })

  it("marks the current issue with another relation from the suggestion's menu, with the reference app's hover card", async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const other = makeIssue({ id: 'issue-other', identifier: 'TST-3', title: 'Import your data', priorityLabel: 'No priority', assignee: undefined })
    const relatedSuggestion = suggestion({ id: 'suggestion-3', type: 'relatedIssue', suggestedIssueId: other.id, metadata: { reasons: ['Both mention imports.'] } })
    respond(issue.id, [relatedSuggestion])
    mocks.createRelation.mockResolvedValue({})
    mocks.fetchIssueRecord.mockResolvedValue(issue)
    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue, other])} />)

    await user.hover(await screen.findByText('Import your data'))
    const card = await screen.findByRole('dialog', { name: 'Why this looks related' })
    expect(within(card).getByText('Both mention imports.')).toBeInTheDocument()
    expect(within(card).getByText('Unassigned')).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: 'Accept related suggestion' })).toBeInTheDocument()
    expect(within(card).getByRole('button', { name: 'Dismiss suggestion' })).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Suggestion options' }))
    expect(await screen.findByText('Mark current issue as')).toBeInTheDocument()
    await user.click(screen.getByRole('menuitem', { name: 'Blocked by' }))
    await waitFor(() => expect(mocks.createRelation).toHaveBeenCalledWith(issue.id, 'blocked_by', other.id))
    expect(mocks.dismissIssueSuggestion).toHaveBeenCalledWith(issue.id, relatedSuggestion.id)
  })

  it('shows the pending shimmer while suggestions are being generated', async () => {
    const issue = triageIssue()
    respond(issue.id, [], {})

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    // The reference app keeps the title and shows the progress line + timer in the footer outside the white card.
    expect(await screen.findByRole('status')).toHaveTextContent('Looking at the issue…')
    const panel = screen.getByRole('region', { name: 'Triage Intelligence' })
    expect(panel).toHaveAttribute('data-state', 'pending')
    expect(panel).toHaveClass('has-footer')
    expect(screen.getByText('Triage Intelligence')).toHaveClass('triage-intelligence-shimmer')
    expect(panel.querySelector('.triage-intelligence-footer .triage-intelligence-elapsed')).toHaveTextContent('0:00')
    expect(panel.querySelector('.triage-intelligence-card .triage-intelligence-footer')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Run again' })).not.toBeInTheDocument()
    expect(screen.queryByText('No suggestions found')).not.toBeInTheDocument()
  })

  it('keeps the generating state while the server reports a background run, then shows its results', async () => {
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    // Heuristic suggestions generated earlier found nothing; the model is now replacing them in the background.
    respond(issue.id, [], { suggestionsGeneratedAt: GENERATED, pending: true, source: 'heuristic' })

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    expect(await screen.findByRole('status')).toHaveTextContent('Looking at the issue…')
    expect(screen.queryByText('No suggestions found')).not.toBeInTheDocument()

    const assignee = suggestion({ suggestedUserId: viewer.id, metadata: { rank: 1, source: 'ai' } })
    respond(issue.id, [assignee], { suggestionsGeneratedAt: '2026-09-13T01:01:00.000Z', pending: false, source: 'ai' })
    expect(await screen.findByRole('button', { name: 'Assign to user: Viewer' }, { timeout: 5000 })).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Triage Intelligence' })).toHaveAttribute('data-state', 'ready')
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Triage Intelligence' })).not.toHaveClass('has-footer')
  }, 10000)

  it('lays the empty state out: white card, footer on the frame outside it, monospace text, plain title', async () => {
    const issue = triageIssue()
    respond(issue.id, [])

    const { container } = renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    const text = await screen.findByText('No suggestions found')
    const panel = screen.getByRole('region', { name: 'Triage Intelligence' })
    const card = panel.querySelector('.triage-intelligence-card') as HTMLElement
    const footer = panel.querySelector('.triage-intelligence-footer') as HTMLElement
    expect(panel).toHaveAttribute('data-state', 'empty')
    expect(panel).toHaveClass('has-footer')
    expect(card.parentElement).toBe(panel)
    expect(footer.parentElement).toBe(panel)
    expect(card).not.toContainElement(footer)
    expect(card).not.toContainElement(text)
    expect(footer).toContainElement(text)
    expect(footer).toContainElement(screen.getByRole('button', { name: 'Run again' }))
    expect(text).toHaveClass('triage-intelligence-footer-text')
    expect(within(card).getByText('Triage Intelligence')).toBeInTheDocument()
    expect(container.querySelector('[class*="gradient"]')).toBeNull()
    expect(card.querySelector('header svg')).toHaveAttribute('data-flow-glyph', 'aiBurst') // The reference app's Triage Intelligence mark is the AI burst, not the triage queue glyph
    expect(screen.getByRole('button', { name: 'Run again' }).querySelector('svg')).toHaveAttribute('data-flow-glyph', 'rerun')

    // The CSS draws the frame hairline, white card, monospace footer text and a plain (not gradient) title.
    const fs = await import('node:' + 'fs') as { readFileSync: (path: string, encoding: 'utf8') => string }
    const styles = fs.readFileSync('src/components/issue/triage-intelligence-suggestions.css', 'utf8')
    expect(styles).toMatch(/\.triage-intelligence-footer-text\s*{[^}]*font:[^;]*"Berkeley Mono"[^;]*monospace/)
    expect(styles).toMatch(/\.triage-intelligence-card\s*{[^}]*background: var\(--triage-card-bg\)[^}]*}/)
    expect(styles).toMatch(/\.triage-intelligence-panel::before\s*{[^}]*border-radius: inherit/)
    expect(styles).not.toMatch(/gradient-text|background-clip: text;\s*-webkit-background-clip: text;\s*font-size/)
    expect(styles).not.toMatch(/triage-ti-gradient/)
  })

  it('shows an error footer with Run again when the suggestions cannot be loaded', async () => {
    const user = userEvent.setup()
    const issue = triageIssue()
    mocks.fetchIssueSuggestions.mockRejectedValue(new Error('boom'))

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    expect(await screen.findByText('Error while trying to find suggestions')).toBeInTheDocument()
    expect(screen.getByRole('region', { name: 'Triage Intelligence' })).toHaveAttribute('data-state', 'failed')
    expect(screen.queryByRole('status')).not.toBeInTheDocument()
    expect(screen.queryByText('No suggestions found')).not.toBeInTheDocument()

    mocks.fetchIssueSuggestions.mockResolvedValue({ issueId: issue.id, suggestions: [], suggestionsGeneratedAt: GENERATED })
    await user.click(screen.getByRole('button', { name: 'Run again' }))
    expect(mocks.refreshIssueSuggestions).toHaveBeenCalledWith(issue.id)
    expect(await screen.findByText('No suggestions found')).toBeInTheDocument()
  })

  it('keeps Run again disabled while a run is in flight', async () => {
    const user = userEvent.setup()
    const issue = triageIssue()
    respond(issue.id, [])
    let finish: (value: unknown) => void = () => {}
    mocks.refreshIssueSuggestions.mockReturnValue(new Promise(resolve => { finish = resolve }))

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    await user.click(await screen.findByRole('button', { name: 'Run again' }))

    expect(await screen.findByRole('status')).toHaveTextContent('Looking at the issue…')
    expect(screen.queryByRole('button', { name: 'Run again' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    expect(await screen.findByRole('menuitem', { name: 'Run again' })).toHaveAttribute('aria-disabled', 'true')
    finish([])
  })

  it('polls a queued refresh and preserves the last suggestions on failure', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const assignee = suggestion({ suggestedUserId: viewer.id })
    respond(issue.id, [assignee], { suggestionsGeneratedAt: GENERATED })
    mocks.refreshIssueSuggestions.mockResolvedValue({ issueId: issue.id, pending: true })
    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    await screen.findByRole('button', { name: 'Assign to user: Viewer' })

    const payload = { issueId: issue.id, suggestions: [assignee], suggestionsGeneratedAt: GENERATED }
    mocks.fetchIssueSuggestions
      .mockResolvedValueOnce({ ...payload, pending: true })
      .mockResolvedValueOnce({ ...payload, pending: false, failed: true })
    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Run again' }))
    expect(await screen.findByRole('status')).toBeInTheDocument()
    expect(await screen.findByText('Error while trying to find suggestions', {}, { timeout: 4500 })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Assign to user: Viewer' })).toBeInTheDocument()

    respond(issue.id, [], { suggestionsGeneratedAt: GENERATED, pending: false })
    await user.click(screen.getByRole('button', { name: 'Run again' }))
    expect(await screen.findByText('No suggestions found')).toBeInTheDocument()
  })

  it('orders property chips before relation rows and folds long relation lists behind Show N more', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const others = Array.from({ length: 6 }, (_, index) => makeIssue({ id: `issue-other-${index}`, identifier: `TST-${30 + index}`, title: `Related ${index}` }))
    const suggestions = [
      suggestion({ id: 'chip', suggestedUserId: viewer.id, metadata: { rank: 1 } }),
      ...others.map((other, index) => suggestion({ id: `rel-${index}`, type: 'relatedIssue', suggestedIssueId: other.id, metadata: { rank: 2 + index } })),
    ]
    respond(issue.id, suggestions)

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue, ...others])} />)

    const chip = await screen.findByRole('button', { name: 'Assign to user: Viewer' })
    const first = await screen.findByText('Related 0')
    expect(chip.compareDocumentPosition(first) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(screen.getByRole('region', { name: 'Triage Intelligence' })).not.toHaveClass('has-footer')
    expect(screen.queryByText('Related 4')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Show 2 more' }))
    expect(screen.getByText('Related 5')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Show less' }))
    expect(screen.queryByText('Related 5')).not.toBeInTheDocument()
  })

  it('shows the empty state and runs again', async () => {
    const user = userEvent.setup()
    const issue = triageIssue()
    respond(issue.id, [])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)

    expect(await screen.findByText('No suggestions found')).toBeInTheDocument()
    const assignee = suggestion({ suggestedUserId: viewer.id })
    respond(issue.id, [assignee])
    await user.click(screen.getByRole('button', { name: 'Run again' }))
    expect(mocks.refreshIssueSuggestions).toHaveBeenCalledWith(issue.id)
    expect(await screen.findByRole('button', { name: 'Assign to user: Viewer' })).toBeInTheDocument()
    expect(screen.queryByText('No suggestions found')).not.toBeInTheDocument()
  })

  it('offers Run again, Dismiss all and Show thinking from the card menu', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    const assignee = suggestion({ suggestedUserId: viewer.id, metadata: { rank: 1, source: 'ai', reasons: ['Owns the importer.'] } })
    const projectSuggestion = suggestion({ id: 'suggestion-2', type: 'project', suggestedProjectId: project.id, metadata: { rank: 2 } })
    respond(issue.id, [assignee, projectSuggestion], { suggestionsGeneratedAt: GENERATED, thinking: 'Compared the issue against recent importer work.' })

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    await screen.findByRole('button', { name: 'Assign to user: Viewer' })

    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Show thinking…' }))
    const dialog = await screen.findByRole('dialog', { name: 'Triage Intelligence thinking' })
    expect(within(dialog).getByText('Compared the issue against recent importer work.')).toBeInTheDocument()
    await user.click(within(dialog).getByRole('button', { name: 'Close' }))

    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Run again' }))
    await waitFor(() => expect(mocks.refreshIssueSuggestions).toHaveBeenCalledWith(issue.id))

    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Dismiss all suggestions' }))
    await waitFor(() => expect(mocks.dismissIssueSuggestion).toHaveBeenCalledTimes(2))
    expect(await screen.findByText('No suggestions found')).toBeInTheDocument()
  })

  it('falls back to the combined reasons when no thinking was recorded', async () => {
    const user = userEvent.setup()
    const issue = triageIssue({ suggestionsGeneratedAt: GENERATED })
    respond(issue.id, [suggestion({ suggestedUserId: viewer.id, metadata: { rank: 1, reasons: ['Owns the importer.'] } })])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    await screen.findByRole('button', { name: 'Assign to user: Viewer' })
    await user.click(screen.getByRole('button', { name: 'Triage Intelligence options' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Show thinking…' }))
    expect(within(await screen.findByRole('dialog')).getByText('Owns the importer.')).toBeInTheDocument()
  })

  it('renders nothing for an issue outside triage without suggestions', () => {
    const issue = makeIssue()
    const { container } = renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    expect(container).toBeEmptyDOMElement()
    expect(mocks.fetchIssueSuggestions).not.toHaveBeenCalled()
  })

  it('keeps showing active suggestions on an accepted issue', async () => {
    const issue = makeIssue({ id: 'issue-triage', triagedAt: GENERATED, suggestionsGeneratedAt: GENERATED })
    respond(issue.id, [suggestion({ suggestedUserId: viewer.id })])

    renderCard(<TriageIntelligenceSuggestions issue={issue} data={bootstrap([issue])} />)
    expect(await screen.findByRole('button', { name: 'Assign to user: Viewer' })).toBeInTheDocument()
  })
})
