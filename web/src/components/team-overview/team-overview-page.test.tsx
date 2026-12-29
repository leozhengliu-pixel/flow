import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { translateToChinese } from '@/i18n/translate'
import { TooltipProvider } from '@/components/ui/tooltip'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, FlowDocument } from '@/types/flow'

const api = vi.hoisted(() => ({
  createDocument: vi.fn(),
  fetchTeamResources: vi.fn(),
  setTeamMembership: vi.fn(),
  pinTeamResource: vi.fn(),
  updateTeamResource: vi.fn(),
  deleteTeamResource: vi.fn(),
  createTeamResourceSection: vi.fn(),
  updateTeamResourceSection: vi.fn(),
  deleteTeamResourceSection: vi.fn(),
}))
const confirm = vi.hoisted(() => vi.fn().mockResolvedValue(false));
vi.mock('@/components/ui/action-dialog-service', () => ({ confirmAction: confirm }));

vi.mock('@/lib/api', async importOriginal => ({
  ...(await importOriginal<typeof import('@/lib/api')>()),
  ...api,
}))

import { TeamOverviewPage } from './team-overview-page'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { ApiError } from '@/lib/api-client'
import { toast } from '@/lib/toast'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

function makeTeamBootstrap(overrides: Partial<BootstrapData> = {}): BootstrapData {
  return makeBootstrap({
    documents: [],
    favorites: [],
    members: [viewer, ...makeBootstrap().users.filter(user => user.id !== viewer.id)].map(user => ({ user, role: 'member' as const, status: 'active' as const, joinedAt: '' })),
    subscriptions: [],
    teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '2026-08-01T00:00:00Z' }],
    teamSettings: {
      'team-1': { teamId: 'team-1', description: '' } as unknown as BootstrapData['teamSettings'][string],
    },
    ...overrides,
  })
}

function renderPage(view: "overview" | "documents" | "loops" | "members", overrides: Partial<BootstrapData> = {}, onReload = vi.fn().mockResolvedValue(undefined), onNavigate = vi.fn(), onDocumentCreated?: (document: FlowDocument) => void) {
  const data = makeTeamBootstrap(overrides)
  return render(
    <I18nProvider><TooltipProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 48 }}>
      <TeamOverviewPage
        data={data}
        onDocumentCreated={onDocumentCreated}
        onNavigate={onNavigate}
        onOpenSidebar={vi.fn()}
        onReload={onReload}
        team={data.teams[0]}
        view={view}
      />
    </VirtuosoMockContext.Provider></TooltipProvider></I18nProvider>,
  )
}

function renderOverview(overrides: Partial<BootstrapData> = {}) {
  return renderPage("overview", overrides)
}

describe('team overview', () => {
  beforeEach(() => {
    confirm.mockReset().mockResolvedValue(false);
    localStorage.clear();
    window.history.replaceState(null, '', '/');
    for (const mock of Object.values(api)) mock.mockReset().mockResolvedValue(undefined);
    api.fetchTeamResources.mockReset().mockResolvedValue({
      resources: [],
      sections: [],
    })
    api.setTeamMembership.mockReset().mockResolvedValue(undefined)
  })

  const section = { id: 'section-1', teamId: 'team-1', name: 'Plans', position: 1, createdAt: '', updatedAt: '' };
  const document: FlowDocument = { id: 'doc-1', title: 'Roadmap', slugId: 'roadmap', content: '', creator: viewer, teamIds: ['team-1'], projectIds: [], subscriberIds: [], favorite: false, revisions: [], createdAt: '2026-09-07T00:00:00Z', updatedAt: '2026-09-07T00:00:00Z' };

  it('keeps saved team names and the parent title in a Chinese overview', () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    const data = makeTeamBootstrap()
    const middle = { ...data.teams[0], name: 'Middle' }
    const parent = { ...middle, id: 'root', key: 'ROOT', name: 'Retired' }
    const child = { ...middle, id: 'child', key: 'SUB', name: 'Review' }
    const settings = data.teamSettings[middle.id]
    renderOverview({
      teams: [middle, parent, child],
      teamSettings: {
        [middle.id]: { ...settings, parentTeamId: parent.id },
        [child.id]: { ...settings, teamId: child.id, parentTeamId: middle.id },
      },
    })
    expect(screen.getByText(translateToChinese('Parent team'))).toBeVisible()
    expect(screen.getByText('子团队')).toBeVisible()
    expect.soft(screen.getByRole('link', { name: 'Retired' })).toHaveAttribute('title', 'Retired')
    expect(screen.getByRole('link', { name: 'Review' })).toBeVisible()
  })

  it('renders the team document onboarding illustration without an empty column header and creates in this team', async () => {
    const user = userEvent.setup();
    api.createDocument.mockResolvedValue(document);
    const { container } = renderPage('documents');
    expect(screen.getByRole('heading', { name: 'Team documents' })).toBeVisible();
    expect(container.querySelector('.team-documents-empty svg')).toHaveAttribute('viewBox','0 0 74 81');
    expect(container.querySelectorAll('.team-documents-empty svg path')).toHaveLength(14);
    expect(container.querySelector('.team-docs-header')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Create document' }));
    await waitFor(() => expect(api.createDocument).toHaveBeenCalledWith({ title: '', teamIds: ['team-1'] }));
  });

  it('opens a new team document without waiting for the team refresh', async () => {
    // On large workspaces the refresh is a full issue bootstrap that can take
    // seconds; the document page fetches a document the data does not hold yet.
    const user = userEvent.setup(), onNavigate = vi.fn();
    const onReload = vi.fn(() => new Promise<void>(() => {}));
    api.createDocument.mockResolvedValue({ ...document, id: 'doc-new', slugId: 'untitled-1', title: '' });
    renderPage('documents', {}, onReload, onNavigate);
    await user.click(screen.getByRole('button', { name: 'Create document' }));
    await waitFor(() => expect(onNavigate).toHaveBeenCalledWith(expect.stringContaining('untitled-1')));
    expect(onReload).toHaveBeenCalled();
  });

  it('applies the create response without reloading the workspace when the caller owns the document list', async () => {
    const user = userEvent.setup(), onReload = vi.fn(), onNavigate = vi.fn(), onDocumentCreated = vi.fn();
    api.createDocument.mockResolvedValue(document);
    renderPage('documents', {}, onReload, onNavigate, onDocumentCreated);
    await user.click(screen.getByRole('button', { name: 'Create document' }));
    await waitFor(() => expect(onDocumentCreated).toHaveBeenCalledWith(document));
    expect(onReload).not.toHaveBeenCalled();
  });

  it('searches documents without replacing a filtered-empty state with onboarding', async () => {
    const user = userEvent.setup();
    renderPage('documents', { documents: [document] });
    fireEvent.keyDown(window,{key:'f',metaKey:true});
    const input = screen.getByRole('textbox',{name:'Find documents'});
    await user.type(input,'missing');
    expect(screen.getByText('No documents matching your search')).toBeVisible();
    expect(screen.queryByRole('button',{name:'Create document'})).toBeNull();
    expect(new URLSearchParams(location.search).get('doc-search')).toBe('missing');
    await user.keyboard('{Escape}');
    expect(screen.getByText('Roadmap')).toBeVisible();
  });

  it('suppresses group headers for grouping=None, shows only chosen columns, and exposes selection actions', async () => {
    const user = userEvent.setup();
    window.history.replaceState(null,'','/?doc-group=none&doc-columns=updated');
    const { container } = renderPage('documents',{documents:[document]});
    const header=container.querySelector<HTMLElement>('.team-docs-header')!,row=container.querySelector<HTMLElement>('.team-docs-row')!;
    expect(header.querySelectorAll('.team-docs-heading')).toHaveLength(2);
    expect(row.querySelectorAll('time')).toHaveLength(1);
    expect(container.querySelector('.team-docs-group')).toBeNull();
    await user.click(screen.getByRole('checkbox',{name:'Select document'}));
    expect(screen.getByRole('toolbar',{name:'Selected documents'})).toHaveTextContent('1');
    await user.click(screen.getByRole('button',{name:'Clear selection'}));
    expect(screen.queryByRole('toolbar',{name:'Selected documents'})).toBeNull();
  });

  it('virtualizes a large ungrouped document collection', async () => {
    window.history.replaceState(null,'','/?doc-group=none');
    const {container} = renderPage('documents',{documents:Array.from({length:1000},(_,i)=>({...document,id:`doc-${i}`,slugId:`doc-${i}`,title:`Document ${i}`}))});
    await waitFor(()=>expect(container.querySelectorAll('.team-docs-row').length).toBeGreaterThan(0));
    expect(container.querySelectorAll('.team-docs-row').length).toBeLessThan(50);
    expect(container.querySelector('[data-virtuoso-scroller]')).not.toBeNull();
  });

  it('confirms deleting a nonempty section and preserves it on cancel', async () => {
    const user = userEvent.setup();
    api.fetchTeamResources.mockResolvedValue({ resources: [{ id: 'pin-1', resourceType: 'document', resourceId: document.id, title: document.title, sectionId: section.id, position: 0 }], sections: [section] });
    renderOverview({ documents: [document] });
    await user.click(await screen.findByRole('button', { name: 'Open menu Plans' }));
    await user.click(screen.getByRole('menuitem', { name: 'Delete…' }));
    await waitFor(() => expect(confirm).toHaveBeenCalledWith('Delete "Plans"?', expect.objectContaining({ description: 'Resources in this section will stay pinned to the page.' })));
    expect(api.deleteTeamResourceSection).not.toHaveBeenCalled();
  });

  it('moves a dragged resource into the target section', async () => {
    api.fetchTeamResources.mockResolvedValue({ resources: [{ id: 'pin-1', resourceType: 'document', resourceId: document.id, title: document.title, sectionId: '', position: 0 }], sections: [section] });
    const { container } = renderOverview({ documents: [document] });
    await screen.findByText('Plans');
    fireEvent.drop(container.querySelector('.team-resource-section.is-named')!, { dataTransfer: { getData: (type: string) => type === 'application/x-flow-team-resource' ? 'pin-1' : '' } });
    await waitFor(() => expect(api.updateTeamResource).toHaveBeenCalledWith('team-1', 'pin-1', { sectionId: 'section-1', position: 0 }, ''));
  });

  it('opens every level by hover and pins an existing document to the originating section', async () => {
    const user = userEvent.setup();
    api.fetchTeamResources.mockResolvedValue({ resources: [], sections: [section] });
    renderOverview({ documents: [document] });
    await user.click(await screen.findByRole('button', { name: 'Open menu Plans' }));
    expect(screen.getByRole('menuitem', { name: 'Copy link' })).toBeVisible();
    await user.hover(screen.getByRole('menuitem', { name: 'Add resources' }));
    fireEvent.pointerMove(await screen.findByRole('menuitem', { name: 'Existing documents' }), { pointerType: 'mouse' });
    fireEvent.click(await screen.findByRole('menuitemcheckbox', { name: 'Roadmap' }));
    await waitFor(() => expect(api.pinTeamResource).toHaveBeenCalledWith('team-1', expect.objectContaining({ sectionId: 'section-1', resourceId: 'doc-1' })));
    expect(screen.getByRole('menuitemcheckbox', { name: 'Roadmap' })).toBeVisible();
  });

  it('moves an existing pin from another section rather than creating a duplicate', async () => {
    const user = userEvent.setup();
    api.fetchTeamResources.mockResolvedValue({ resources: [{ id: 'pin-1', teamId: 'team-1', resourceType: 'document', resourceId: document.id, title: document.title, sectionId: '', position: 0 }], sections: [section] });
    renderOverview({ documents: [document] });
    await user.click(await screen.findByRole('button', { name: 'Open menu Plans' }));
    await user.hover(screen.getByRole('menuitem', { name: 'Add resources' }));
    fireEvent.pointerMove(await screen.findByRole('menuitem', { name: 'Existing documents' }), { pointerType: 'mouse' });
    fireEvent.click(await screen.findByRole('menuitemcheckbox', { name: 'Roadmap' }));
    await waitFor(() => expect(api.updateTeamResource).toHaveBeenCalledWith('team-1', 'pin-1', { sectionId: 'section-1' }, ''));
    expect(api.pinTeamResource).not.toHaveBeenCalled();
  });

  it('allows unpinning an already selected document', async () => {
    const user = userEvent.setup();
    api.fetchTeamResources.mockResolvedValue({ resources: [{ id: 'pin-1', teamId: 'team-1', resourceType: 'document', resourceId: document.id, title: document.title, sectionId: section.id, position: 0 }], sections: [section] });
    renderOverview({ documents: [document] });
    await user.click(await screen.findByRole('button', { name: 'Open menu Plans' }));
    await user.hover(screen.getByRole('menuitem', { name: 'Add resources' }));
    fireEvent.pointerMove(await screen.findByRole('menuitem', { name: 'Existing documents' }), { pointerType: 'mouse' });
    const choice = await screen.findByRole('menuitemcheckbox', { name: 'Roadmap' });
    expect(choice).toHaveAttribute('aria-checked', 'true');
    fireEvent.click(choice);
    await waitFor(() => expect(api.deleteTeamResource).toHaveBeenCalledWith('team-1', 'pin-1', ''));
  });

  describe('document rows in team resources', () => {
    const pin = (overrides = {}) => ({ id: 'pin-1', teamId: 'team-1', resourceType: 'document', resourceId: document.id, title: 'Stale stored title', sectionId: '', position: 0, ...overrides });

    it('shows the live document title and Untitled for an empty title, with a document glyph', async () => {
      const untitled = { ...document, id: 'doc-2', slugId: 'doc-2', title: '', icon: 'Rocket', color: '#5e6ad2' };
      api.fetchTeamResources.mockResolvedValue({ resources: [pin(), pin({ id: 'pin-2', resourceId: 'doc-2', title: 'Untitled' })], sections: [] });
      const { container } = renderOverview({ documents: [document, untitled] });
      const rows = await waitFor(() => {
        const found = container.querySelectorAll('.team-resource-row');
        expect(found).toHaveLength(2);
        return [...found];
      });
      expect(rows[0].querySelector('.team-resource-title')).toHaveTextContent('Roadmap');
      expect(rows[0]).not.toHaveTextContent('Stale stored title');
      expect(rows[1].querySelector('.team-resource-title')).toHaveTextContent('Untitled');
      expect(rows[0].querySelector('.team-resource-icon svg')).not.toBeNull();
      // Rows are links with no inline "…" button; the menu is on right click.
      expect(rows[0].tagName).toBe('A');
      expect(rows[0]).toHaveAttribute('href', '/workspace/document/roadmap');
      expect(screen.queryByRole('button', { name: /^Open menu Roadmap/ })).toBeNull();
    });

    it('opens the document menu on right click with Unpin from overview first and unpins at once', async () => {
      const user = userEvent.setup();
      api.fetchTeamResources.mockResolvedValue({ resources: [pin()], sections: [section] });
      const { container } = renderOverview({ documents: [document] });
      await waitFor(() => expect(container.querySelector('.team-resource-row')).not.toBeNull());
      fireEvent.contextMenu(container.querySelector('.team-resource-row')!);
      const menu = await screen.findByRole('menu');
      const labels = within(menu).getAllByRole('menuitem').map(item => item.textContent ?? '');
      const at = (label: string) => labels.findIndex(text => text.startsWith(label));
      for (const label of ['Unpin from overview', 'Duplicate', 'New template from document', 'Rename…', 'Favorite', 'Copy', 'Remind me', 'Show document history', 'Delete']) expect(at(label), label).toBeGreaterThanOrEqual(0);
      expect(at('Unpin from overview')).toBe(0);
      expect(at('Move to')).toBe(-1);
      await user.click(within(menu).getByRole('menuitem', { name: 'Unpin from overview' }));
      expect(container.querySelector('.team-resource-row')).toBeNull();
      await waitFor(() => expect(api.deleteTeamResource).toHaveBeenCalledWith('team-1', 'pin-1', ''));
      expect(api.fetchTeamResources).toHaveBeenCalledTimes(1);
    });

    it('offers Copy link, Unpin, Edit and Delete for links', async () => {
      api.fetchTeamResources.mockResolvedValue({ resources: [{ id: 'pin-link', teamId: 'team-1', resourceType: 'link', resourceId: '', url: 'https://example.com/spec', title: 'Spec', sectionId: '', position: 0 }], sections: [] });
      const { container } = renderOverview({ documents: [document] });
      await waitFor(() => expect(container.querySelector('.team-resource-row')).not.toBeNull());
      const row = container.querySelector('.team-resource-row')!;
      expect(row).toHaveAttribute('href', 'https://example.com/spec');
      expect(row).toHaveAttribute('target', '_blank');
      fireEvent.contextMenu(row);
      const menu = await screen.findByRole('menu');
      expect(within(menu).getAllByRole('menuitem').map(item => item.textContent)).toEqual(['Copy link', 'Unpin', 'Edit', 'Delete']);
    });

    it('checks the session before pinning a new team document', async () => {
      const user = userEvent.setup()
      api.createDocument.mockImplementationOnce(async () => {
        clearSessionCaches(viewer.id)
        return document
      })
      renderOverview({ documents: [] })
      await user.click(await screen.findByRole('button', { name: 'Add resources' }))
      await user.click(await screen.findByRole('menuitem', { name: 'New document' }))
      expect(api.createDocument).toHaveBeenCalledOnce()
      expect(api.pinTeamResource).not.toHaveBeenCalled()
    })

    it('creates an untitled document when adding a new pinned document', async () => {
      const user = userEvent.setup();
      api.createDocument.mockResolvedValue({ ...document, id: 'doc-new', slugId: 'untitled-1', title: '' });
      renderOverview({ documents: [] });
      await user.click(await screen.findByRole('button', { name: 'Add resources' }));
      await user.click(await screen.findByRole('menuitem', { name: 'New document' }));
      await waitFor(() => expect(api.createDocument).toHaveBeenCalledWith({ title: '', teamIds: ['team-1'] }));
      await waitFor(() => expect(api.pinTeamResource).toHaveBeenCalledWith('team-1', expect.objectContaining({ resourceType: 'document', resourceId: 'doc-new', title: 'Untitled' })));
    });
  });

  it('persists collapsed sections and supports Alt toggling all sections', async () => {
    api.fetchTeamResources.mockResolvedValue({ resources: [], sections: [section, { ...section, id: 'section-2', name: 'Notes' }] });
    renderOverview();
    const controls = await screen.findAllByRole('button', { name: 'Collapse section' });
    fireEvent.click(controls[0], { altKey: true });
    expect(screen.getAllByRole('button', { name: 'Expand section' })).toHaveLength(2);
    expect(JSON.parse(localStorage.getItem('flow:team:team-1:collapsed-sections') ?? '[]')).toEqual(['section-1', 'section-2']);
  });

  it('does not save a canceled rename on blur', async () => {
    const user = userEvent.setup();
    api.fetchTeamResources.mockResolvedValue({ resources: [], sections: [section] });
    renderOverview();
    await user.click(await screen.findByRole('button', { name: 'Open menu Plans' }));
    await user.click(screen.getByRole('menuitem', { name: 'Rename…' }));
    const input = await screen.findByRole('textbox', { name: 'Rename section' });
    await user.clear(input); await user.type(input, 'Changed'); await user.keyboard('{Escape}');
    expect(api.updateTeamResourceSection).not.toHaveBeenCalled();
    expect(screen.getByText('Plans')).toBeVisible();
  });

  it('adds a section without refetching the resources or the workspace', async () => {
    const user = userEvent.setup(), onReload = vi.fn().mockResolvedValue(undefined);
    api.createTeamResourceSection.mockResolvedValue(section);
    renderPage("overview", {}, onReload);
    await waitFor(() => expect(api.fetchTeamResources).toHaveBeenCalledTimes(1));
    await user.click(screen.getByRole('button', { name: 'Add section' }));
    await user.type(screen.getByRole('textbox', { name: 'Section name' }), 'Plans{Enter}');
    expect(await screen.findByText('Plans')).toBeVisible();
    expect(api.fetchTeamResources).toHaveBeenCalledTimes(1);
    expect(onReload).not.toHaveBeenCalled();
  });

  it('commits a new section on blur only once', async () => {
    const user = userEvent.setup(); renderOverview();
    await user.click(screen.getByRole('button', { name: 'Add section' }));
    const input = screen.getByRole('textbox', { name: 'Section name' });
    await user.type(input, 'Plans'); fireEvent.blur(input);
    await waitFor(() => expect(api.createTeamResourceSection).toHaveBeenCalledWith('team-1', 'Plans'));
    expect(api.createTeamResourceSection).toHaveBeenCalledTimes(1);
  });

  it('renders the measured team header, tabs, resources, members, and shortcuts', async () => {
    renderOverview()
    await waitFor(() => expect(api.fetchTeamResources).toHaveBeenCalledWith(expect.any(String), 'team-1', expect.any(AbortSignal)))

    expect(screen.getByRole('heading', { level: 2, name: 'Test team' })).toBeVisible()
    expect(screen.getByRole('navigation', { name: 'Team views' })).toBeVisible()
    expect(screen.getByRole('link', { name: 'Overview' })).toHaveAttribute('aria-current', 'page')
    expect(screen.getByRole('button', { name: 'Choose team icon' })).toBeVisible()
    expect(screen.getByRole('heading', { name: 'Team resources' })).toBeVisible()
    expect(screen.getByText('Add documents and links. Organize by creating sections.')).toBeVisible()
    expect(screen.getByText('Go to')).toBeVisible()
    expect(screen.getByRole('link', { name: 'Team settings' })).toBeVisible()
    expect(screen.queryByRole('link', { name: 'Cycles' })).not.toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Views' })).toBeVisible()
    expect(screen.getByRole('link', { name: 'Loops' })).toHaveAttribute('href', '/workspace/team/TST/loops')
  })

  it('hides the Loops tab when the workspace flag is off', async () => {
    renderOverview({
      workspaceSettings: { ...makeBootstrap().workspaceSettings, featureFlags: { loops: false } },
    })
    await waitFor(() => expect(api.fetchTeamResources).toHaveBeenCalledWith(expect.any(String), 'team-1', expect.any(AbortSignal)))
    expect(screen.queryByRole('link', { name: 'Loops' })).not.toBeInTheDocument()
  })

  it('uses the reference app resource menu and creates sections inline', async () => {
    const user = userEvent.setup()
    renderOverview()

    await user.click(screen.getByRole('button', { name: 'Add resources' }))
    expect(screen.getByRole('menuitem', { name: 'New document' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'Existing documents' })).toBeVisible()
    expect(screen.getByRole('menuitem', { name: 'New link…' })).toBeVisible()
    await user.keyboard('{Escape}')

    await user.click(screen.getByRole('button', { name: 'Add section' }))
    expect(screen.getByRole('textbox', { name: 'Section name' })).toBeVisible()
    expect(screen.queryByRole('dialog', { name: 'Add section' })).not.toBeInTheDocument()
  })

  it('opens the member picker and persists selected workspace members', async () => {
    const user = userEvent.setup()
    renderOverview()

    await user.click(screen.getByRole('button', { name: 'Add members' }))
    expect(screen.getByRole('dialog', { name: 'Add members to Test team' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Select members' }))
    await user.click(screen.getByRole('menuitemcheckbox', { name: 'Teammate' }))
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Add members' }))

    await waitFor(() =>
      expect(api.setTeamMembership).toHaveBeenCalledWith(
        'workspace',
        'team-1',
        'user-2',
        true,
        'member',
      ),
    )
  })

  it.each(['sign-out', 'workspace switch', 'last failure'])('handles team membership batches after a %s', async change => {
    window.history.replaceState(null, '', '/workspace/settings')
    const error = vi.spyOn(toast, 'error').mockImplementation(() => 0)
    onTestFinished(() => { error.mockRestore() })
    const reload = vi.fn().mockResolvedValue(undefined)
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const user = userEvent.setup()
    const candidates = Array.from({ length: change === 'last failure' ? 5 : 6 }, (_, i) => ({ ...teammate, id: 'candidate-' + i, displayName: 'Candidate ' + i }))
    const users = [viewer, ...candidates]
    api.setTeamMembership.mockImplementation(async () => {
      if (api.setTeamMembership.mock.calls.length !== 5) return
      await pending
      if (change === 'last failure') throw new Error('Member not added')
    })
    const view = renderPage('members', { users, members: users.map(person => ({ user: person, role: 'member', status: 'active', joinedAt: '' })) }, reload)
    await user.click(screen.getByRole('button', { name: 'Add a member' }))
    const dialog = screen.getByRole('dialog', { name: 'Add members to Test team' })
    await user.click(within(dialog).getByRole('button', { name: 'Select members' }))
    for (const candidate of candidates) await user.click(screen.getByRole('menuitemcheckbox', { name: candidate.displayName }))
    await user.keyboard('{Escape}')
    await user.click(within(dialog).getByRole('button', { name: 'Add members' }))
    expect(api.setTeamMembership).toHaveBeenCalledTimes(5)
    if (change === 'sign-out') clearSessionCaches(viewer.id)
    else {
      view.unmount()
      window.history.replaceState(null, '', '/other/inbox')
    }
    await act(async () => { finish(); await pending })
    expect(api.setTeamMembership.mock.calls.map(([key, , id]) => [key, id])).toEqual(
      candidates.slice(0, change === 'sign-out' ? 5 : candidates.length).map(person => ['workspace', person.id]),
    )
    if (change === 'last failure') expect(error).toHaveBeenCalledWith('Member not added')
    else expect(error).not.toHaveBeenCalled()
    expect(reload).toHaveBeenCalledTimes(change === 'sign-out' ? 0 : 1)
  })

  it('retries only failed member additions while reconciliation is pending', async () => {
    const user = userEvent.setup()
    const candidate = { ...teammate, id: 'candidate', displayName: 'Candidate' }
    const users = [viewer, teammate, candidate]
    const refresh = vi.fn(() => new Promise<void>(() => {}))
    api.setTeamMembership.mockResolvedValueOnce(undefined).mockRejectedValueOnce(new ApiError('Try again', 503))
    renderPage('members', { users, members: users.map(person => ({ user: person, role: 'member', status: 'active', joinedAt: '' })) }, refresh)

    await user.click(screen.getByRole('button', { name: 'Add a member' }))
    const dialog = screen.getByRole('dialog', { name: 'Add members to Test team' })
    await user.click(within(dialog).getByRole('button', { name: 'Select members' }))
    await user.click(screen.getByRole('menuitemcheckbox', { name: 'Teammate' }))
    await user.click(screen.getByRole('menuitemcheckbox', { name: 'Candidate' }))
    await user.keyboard('{Escape}')
    const submit = within(dialog).getByRole('button', { name: 'Add members' })
    await user.click(submit)
    await waitFor(() => expect(refresh).toHaveBeenCalledTimes(1))
    expect(submit).toBeEnabled()
    await user.click(submit)

    await waitFor(() => expect(dialog).not.toBeInTheDocument())
    expect(api.setTeamMembership.mock.calls.map(([, , id]) => id)).toEqual([teammate.id, candidate.id, candidate.id])
  })

  it('provides the complete team document filter and display controls', async () => {
    const user = userEvent.setup()
    const project = { ...makeBootstrap().projects[0], id: 'project-docs', name: 'Website', teamIds: ['team-1'] }
    const pinned = { id: 'pin-doc', teamId: 'team-1', resourceType: 'document', resourceId: document.id, title: document.title, position: 0, createdAt: '', updatedAt: '' }
    api.fetchTeamResources.mockResolvedValue({ resources: [pinned], sections: [] })
    renderPage('documents', { documents: [{ ...document, projectIds: [project.id] }, { ...document, id: 'doc-team', slugId: 'team-notes', title: 'Team notes' }], projects: [project] })

    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    for (const label of ['Advanced filter', 'Creator', 'Owner', 'Project', 'Dates']) expect(screen.getByRole('option', { name: new RegExp(`^${label}`) })).toBeVisible()
    await user.keyboard('{Escape}')

    await user.click(screen.getByRole('button', { name: 'Display options' }))
    expect(screen.getByRole('combobox', { name: 'Grouping' })).toHaveTextContent('Project')
    expect(screen.getByRole('combobox', { name: 'Ordering' })).toHaveTextContent('Name')
    expect(screen.getByRole('checkbox', { name: 'Show inactive projects' })).not.toBeChecked()
    expect(screen.getByRole('checkbox', { name: 'Show only my projects' })).not.toBeChecked()
    expect(screen.getByRole('button', { name: 'Owner', pressed: true })).toBeVisible()
    await user.keyboard('{Escape}')

    expect(screen.getByText('Team documents')).toBeVisible()
    expect(screen.getByText('Website')).toBeVisible()
    expect(screen.getByText('Roadmap')).toBeVisible()
    await user.click(screen.getAllByRole('button', { name: 'Collapse group' })[1])
    expect(screen.queryByText('Roadmap')).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Expand group' }))
    expect(await screen.findByText('Roadmap')).toBeVisible()
  })

  it('makes document pinning and advanced filter matching functional', async () => {
    const user = userEvent.setup()
    api.fetchTeamResources.mockResolvedValue({ resources: [], sections: [] })
    renderPage('documents', { documents: [document] })
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(screen.getByRole('menuitem', { name: 'Pin to overview' }))
    await waitFor(() => expect(api.pinTeamResource).toHaveBeenCalledWith('team-1', expect.objectContaining({ resourceId: 'doc-1' })))

    await user.click(screen.getByRole('button', { name: 'Add filter' }))
    await user.click(screen.getByRole('option', { name: /^Advanced filter/ }))
    const advanced = await screen.findByRole('dialog', { name: 'Advanced filter' })
    await user.click(within(advanced).getByRole('button', { name: 'Add filter' }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Creator/ }))
    await user.click(await screen.findByRole('option', { name: new RegExp(`^${viewer.displayName}`) }))
    // The advanced chip now holds "Creator is <viewer>" and the matching document stays listed.
    expect(await screen.findByText(viewer.displayName, { selector: '[data-advanced-chip] *' })).toBeVisible()
    expect(screen.getByText('Roadmap')).toBeVisible()
  })

  it('sorts members, configures columns, and virtualizes a long independently scrollable list', async () => {
    const user = userEvent.setup()
    const extraUsers = Array.from({ length: 100 }, (_, index) => ({ ...viewer, id: `member-${index}`, name: `person-${String(index).padStart(3, '0')}`, displayName: `Person ${String(index).padStart(3, '0')}`, email: `person-${index}@example.com` }))
    const teamMembers = extraUsers.map((person, index) => ({ teamId: 'team-1', userId: person.id, role: index === 0 ? 'owner' as const : 'member' as const, joinedAt: '' }))
    renderPage('members', { users: extraUsers, members: extraUsers.map(user => ({ user, role: 'member' as const, status: 'active' as const, joinedAt: '' })), teamMembers })

    const list = screen.getByRole('list', { name: 'Team members' })
    expect(list).toHaveClass('team-members-scroll')
    expect(globalThis.document.querySelectorAll('.team-member-row').length).toBeLessThan(100)
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('button', { name: 'Email', pressed: true }))
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    expect(screen.queryByRole('button', { name: 'Email' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'A-Z' })).not.toBeInTheDocument()
    const nameHeader = screen.getByRole('button', { name: 'Order by Name, sorted ascending' })
    expect(nameHeader).toHaveTextContent(/^Name$/)
    expect(nameHeader.querySelector('svg[data-direction="ascending"]')).not.toBeNull()
    await user.click(nameHeader)
    expect(screen.getByRole('button', { name: 'Order by Name, sorted descending' }).querySelector('svg[data-direction="descending"]')).not.toBeNull()
    expect(globalThis.document.querySelector('.team-member-row strong')).toHaveTextContent('Person 099')
  })

  it('uses the reference app\'s ordering control and Show applications toggle in display options', async () => {
    const user = userEvent.setup()
    const app = { ...viewer, id: 'app-user', name: 'flow-app', displayName: 'Flow App', email: 'bot@apps.example.test', app: true }
    const guest = { ...viewer, id: 'guest-user', name: 'Guest Person', displayName: 'Guest Person', email: 'guest@example.test' }
    renderPage('members', {
      users: [viewer, app, guest],
      members: [{ user: viewer, role: 'member', status: 'active', joinedAt: '' }, { user: app, role: 'app', status: 'active', joinedAt: '' }, { user: guest, role: 'guest', status: 'active', joinedAt: '' }],
      teamMembers: [viewer, app, guest].map(person => ({ teamId: 'team-1', userId: person.id, role: person.id === viewer.id ? 'owner' as const : 'member' as const, joinedAt: '' })),
    })
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    expect(screen.queryByRole('combobox')).not.toBeInTheDocument()
    expect(screen.getByText('Ordering')).toBeVisible()
    const direction = screen.getByRole('button', { name: 'Sort descending' })
    const pill = screen.getByRole('button', { name: 'Choose ordering' })
    expect(pill).toHaveTextContent('Name')
    expect(direction.compareDocumentPosition(pill) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    const switches = [...globalThis.document.querySelectorAll('.workspace-directory-display-menu__toggles label')].map(item => item.textContent)
    expect(switches).toEqual(['Show owners and admins', 'Show members', 'Show guests', 'Show applications', 'Show invited'])
    expect(screen.getAllByRole('button', { pressed: true }).map(item => item.textContent)).toEqual(['Email', 'Role'])
    await user.click(screen.getByRole('switch', { name: 'Show applications' }))
    expect(screen.queryByText('Flow App')).not.toBeInTheDocument()
    expect(screen.getByText('Guest Person')).toBeInTheDocument()
    await user.click(pill)
    const email = screen.getByRole('menuitem', { name: 'Email' })
    expect(screen.getByRole('menuitem', { name: 'Name' }).querySelector('svg')).not.toBeNull()
    expect(email.querySelector('svg')).toBeNull()
    await user.click(email)
    expect(screen.getByRole('button', { name: 'Order by Email, sorted ascending' })).toBeInTheDocument()
    expect(JSON.parse(localStorage.getItem('flow:team:team-1:member-directory')!)).toMatchObject({ ordering: 'email', visibility: { applications: false } })
  })

  it('renders full name over username and a single the reference app role badge per member', () => {
    const users = [
      { ...viewer, username: 'bcgroupdev', name: 'Skyler Anderson', displayName: 'Skyler Anderson', email: 'bcgroupdev@gmail.com' },
      { ...viewer, id: 'admin-user', name: 'Ada Admin', displayName: 'Ada Admin', email: 'ada@example.test' },
      { ...viewer, id: 'team-owner', name: 'Tom Owner', displayName: 'Tom Owner', email: 'tom@example.test' },
      { ...viewer, id: 'plain', name: 'Pat Plain', displayName: 'Pat Plain', email: 'Pat.Plain+x@example.test' },
      { ...viewer, id: 'guest', name: 'Gus Guest', displayName: 'Gus Guest', email: 'gus@example.test' },
    ]
    const roles = ['owner', 'admin', 'member', 'member', 'guest'] as const
    renderPage('members', {
      users,
      members: users.map((user, index) => ({ user, role: roles[index], status: 'active' as const, joinedAt: '' })),
      teamMembers: users.map(user => ({ teamId: 'team-1', userId: user.id, role: user.id === viewer.id || user.id === 'team-owner' ? 'owner' as const : 'member' as const, joinedAt: '' })),
    })
    const row = (name: string) => screen.getByText(name, { selector: 'strong' }).closest('.team-member-row') as HTMLElement
    const skyler = row('Skyler Anderson')
    expect(skyler.querySelector('.team-members-person small')).toHaveTextContent(/^bcgroupdev$/)
    expect(within(skyler).getAllByText('Skyler Anderson')).toHaveLength(1)
    expect(within(skyler).getByText('Workspace owner')).toHaveClass('team-members-role-badge')
    expect(within(skyler).queryByText('Team owner')).not.toBeInTheDocument()
    expect(within(row('Ada Admin')).getByText('Workspace admin')).toHaveClass('team-members-role-badge')
    expect(within(row('Tom Owner')).getByText('Team owner')).toHaveClass('team-members-role-badge')
    const plain = row('Pat Plain')
    expect(plain.querySelector('.team-members-person small')).toHaveTextContent(/^pat.plainx$/)
    expect(plain.querySelector('.team-members-role')).toHaveTextContent(/^Member$/)
    expect(plain.querySelector('.team-members-role-badge')).toBeNull()
    expect(row('Gus Guest').querySelector('.team-members-role')).toHaveTextContent(/^Guest$/)
    expect(row('Gus Guest').querySelector('.team-members-role-badge')).toBeNull()
  })

  it('offers the reference app\'s row menu for other members and reveals the trigger only on hover or focus', async () => {
    const user = userEvent.setup()
    const other = { ...viewer, id: 'other-user', name: 'Olive Other', displayName: 'Olive Other', email: 'olive@example.test' }
    const managed = { ...viewer, id: 'managed-user', name: 'Mona Managed', displayName: 'Mona Managed', email: 'mona@example.test' }
    renderPage('members', {
      viewerRole: 'owner',
      users: [viewer, other, managed],
      members: [viewer, other, managed].map(person => ({ user: person, role: person.id === viewer.id ? 'owner' as const : 'member' as const, status: 'active' as const, joinedAt: '' })),
      teamMembers: [
        { teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '' },
        { teamId: 'team-1', userId: other.id, role: 'member', joinedAt: '' },
        { teamId: 'team-1', userId: managed.id, role: 'member', joinedAt: '', managed: true, managedSource: 'scim' },
      ],
    })
    const row = (name: string) => screen.getByText(name, { selector: 'strong' }).closest('.team-member-row') as HTMLElement
    await user.click(within(row('Olive Other')).getByRole('button', { name: 'Open menu' }))
    const menu = screen.getByRole('menu')
    expect(within(menu).getAllByRole('menuitem').map(item => item.textContent)).toEqual(['Make team owner', 'Remove from team…'])
    expect(within(menu).getByRole('separator')).toBeInTheDocument()
    expect(within(menu).queryByRole('menuitem', { name: 'View profile' })).not.toBeInTheDocument()
    confirm.mockResolvedValueOnce(true)
    await user.click(within(menu).getByRole('menuitem', { name: 'Remove from team…' }))
    await waitFor(() => expect(api.setTeamMembership).toHaveBeenCalledWith('workspace', 'team-1', 'other-user', false, 'member'))
    await user.click(within(row('Mona Managed')).getByRole('button', { name: 'Open menu' }))
    expect(screen.getByRole('menuitem', { name: 'Remove from team…' })).toHaveAttribute('data-disabled')
    expect(screen.getByRole('menuitem', { name: 'Remove from team…' })).toHaveAttribute('title', 'Managed by SCIM')
    await user.keyboard('{Escape}')
    await user.click(within(row('Viewer')).getByRole('button', { name: 'Open menu' }))
    expect(screen.getAllByRole('menuitem').map(item => item.textContent)).toEqual(['Leave team…'])
    // jsdom loads no stylesheets; read the rule itself (Node APIs are untyped in this project).
    const fs = (await import(/* @vite-ignore */ `node:${'fs'}`)) as { readFileSync: (path: string, encoding: 'utf8') => string }
    const cwd = (globalThis as unknown as { process: { cwd: () => string } }).process.cwd()
    const css = fs.readFileSync(`${cwd}/src/components/team-overview/team-overview-page.css`, 'utf8')
    expect(css).toMatch(/\.team-member-row>button\{[^}]*opacity:0/)
    expect(css).toContain('.team-member-row:hover>button,.team-member-row:focus-within>button,.team-member-row>button[data-state=open]{opacity:1}')
    expect(css).toMatch(/\.team-member-row:hover,\.team-member-row:focus-within\{background:var\(--project-row-hover-bg\)\}/)
  })

  it('searches add-member candidates by employee id and can add a team owner', async () => {
    const user = userEvent.setup()
    const employee = { ...viewer, id: 'employee-user', userId: '25062215', name: 'liuzheng', displayName: '刘峥', email: 'liu@example.com' }
    renderPage('overview', { users: [viewer, employee], members: [viewer, employee].map(person => ({ user: person, role: 'member' as const, status: 'active' as const, joinedAt: '' })) })
    await user.click(screen.getByRole('button', { name: 'Add members' }))
    await user.click(screen.getByRole('button', { name: 'Select members' }))
    await user.type(screen.getByRole('textbox', { name: 'Search members…' }), '25062215')
    await user.click(screen.getByRole('menuitemcheckbox', { name: '刘峥' }))
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('button', { name: 'Team owner' }))
    await user.click(screen.getByRole('button', { name: 'Add members' }))
    await waitFor(() => expect(api.setTeamMembership).toHaveBeenCalledWith('workspace', 'team-1', 'employee-user', true, 'owner'))
  })

  it('separates team and workspace roles, shows invitations, and applies visibility controls', async () => {
    const user = userEvent.setup()
    renderPage('members', {
      viewerRole: 'owner',
      members: [{ user: viewer, role: 'owner', status: 'active', joinedAt: '' }],
      invitations: [{ id: 'invite-team', workspaceId: 'workspace-1', email: 'invited@example.com', role: 'member', teamIds: ['team-1'], status: 'pending', inviterId: viewer.id, expiresAt: '', createdAt: '' }],
    })
    expect(screen.queryByText('Team owner')).not.toBeInTheDocument()
    expect(screen.getByText('Workspace owner')).toHaveClass('team-members-role-badge')
    expect(screen.getAllByText('invited@example.com')).toHaveLength(2)
    expect(screen.getByText('Invited')).toHaveClass('team-members-role-badge')
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(screen.getByRole('switch', { name: 'Show invited' }))
    expect(screen.queryByText('invited@example.com')).not.toBeInTheDocument()
  })

  it('keeps management controls hidden while preserving a member self-leave menu', async () => {
    const user = userEvent.setup()
    const settings = { ...makeBootstrap().teamSettings?.['team-1'], teamId: 'team-1', memberPermission: 'owners' } as BootstrapData['teamSettings'][string]
    renderPage('members', { viewerRole: 'member', teamSettings: { 'team-1': settings }, members: [{ user: viewer, role: 'member', status: 'active', joinedAt: '' }], teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'member', joinedAt: '' }] })
    expect(screen.queryByRole('button', { name: 'Add a member' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    expect(screen.getByRole('menuitem', { name: 'Leave team…' })).toBeVisible()
    expect(screen.queryByRole('menuitem', { name: 'Make team owner' })).not.toBeInTheDocument()
  })

  it('shows a loading state instead of a viewer-only roster while a delayed full bootstrap upgrades a project-list projection', () => {
    const teammate = { ...viewer, id: 'user-2', name: 'teammate', displayName: 'Teammate', email: 'teammate@example.com' }
    const partialData = makeTeamBootstrap({
      issueCollectionPaged: true,
      members: [],
      invitations: [],
      users: [viewer],
      teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '2026-08-01T00:00:00Z' }],
    })
    const fullData = makeTeamBootstrap({
      issueCollectionPaged: false,
      users: [viewer, teammate],
      members: [
        { user: viewer, role: 'owner', status: 'active', joinedAt: '' },
        { user: teammate, role: 'member', status: 'active', joinedAt: '' },
      ],
      invitations: [],
      teamMembers: [
        { teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '2026-08-01T00:00:00Z' },
        { teamId: 'team-1', userId: teammate.id, role: 'member', joinedAt: '2026-08-02T00:00:00Z' },
      ],
    })
    const onReload = vi.fn().mockResolvedValue(undefined)
    const { rerender } = render(
      <I18nProvider><TooltipProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 48 }}>
        <TeamOverviewPage
          data={partialData}
          membersPending
          onNavigate={vi.fn()}
          onOpenSidebar={vi.fn()}
          onReload={onReload}
          team={partialData.teams[0]}
          view="members"
        />
      </VirtuosoMockContext.Provider></TooltipProvider></I18nProvider>,
    )

    expect(screen.getByRole('status', { name: 'Loading team members' })).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'Team members' })).not.toBeInTheDocument()
    expect(onReload).not.toHaveBeenCalled()

    rerender(
      <I18nProvider><TooltipProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 48 }}>
        <TeamOverviewPage
          data={fullData}
          membersPending={false}
          onNavigate={vi.fn()}
          onOpenSidebar={vi.fn()}
          onReload={onReload}
          team={fullData.teams[0]}
          view="members"
        />
      </VirtuosoMockContext.Provider></TooltipProvider></I18nProvider>,
    )

    expect(screen.queryByRole('status', { name: 'Loading team members' })).not.toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'Team members' })).toBeVisible()
    expect(screen.getByText('Viewer', { selector: 'strong' })).toBeVisible()
    expect(screen.getByText('Teammate', { selector: 'strong' })).toBeVisible()
    expect(screen.getByText('Workspace owner')).toHaveClass('team-members-role-badge')
  })

  it('refreshes a partial project-list roster on mount and discards stale completions after a workspace switch', async () => {
    const wsATeammate = { ...viewer, id: 'user-a2', name: 'alice', displayName: 'Alice Alpha', email: 'alice@alpha.test' }
    const wsBTeammate = { ...viewer, id: 'user-b2', name: 'bob', displayName: 'Bob Beta', email: 'bob@beta.test' }
    const wsAPartial = makeTeamBootstrap({
      workspace: { ...makeBootstrap().workspace, id: 'ws-a', urlKey: 'alpha', name: 'Alpha' },
      issueCollectionPaged: true,
      members: [],
      invitations: [],
      users: [viewer],
      teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '' }],
    })
    const wsBPartial = makeTeamBootstrap({
      workspace: { ...makeBootstrap().workspace, id: 'ws-b', urlKey: 'beta', name: 'Beta' },
      issueCollectionPaged: true,
      members: [],
      invitations: [],
      users: [viewer],
      teamMembers: [{ teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '' }],
    })
    const wsBFull = makeTeamBootstrap({
      workspace: { ...makeBootstrap().workspace, id: 'ws-b', urlKey: 'beta', name: 'Beta' },
      issueCollectionPaged: false,
      users: [viewer, wsBTeammate],
      members: [
        { user: viewer, role: 'owner', status: 'active', joinedAt: '' },
        { user: wsBTeammate, role: 'member', status: 'active', joinedAt: '' },
      ],
      invitations: [],
      teamMembers: [
        { teamId: 'team-1', userId: viewer.id, role: 'owner', joinedAt: '' },
        { teamId: 'team-1', userId: wsBTeammate.id, role: 'member', joinedAt: '' },
      ],
    })
    let resolveAlpha!: () => void
    let resolveBeta!: () => void
    const reloadAlpha = vi.fn(() => new Promise<void>(resolve => { resolveAlpha = resolve }))
    const reloadBeta = vi.fn(() => new Promise<void>(resolve => { resolveBeta = resolve }))
    const wrap = (data: BootstrapData, onReload: () => Promise<void>) => (
      <I18nProvider><TooltipProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 48 }}>
        <TeamOverviewPage
          data={data}
          onNavigate={vi.fn()}
          onOpenSidebar={vi.fn()}
          onReload={onReload}
          team={data.teams[0]}
          view="members"
        />
      </VirtuosoMockContext.Provider></TooltipProvider></I18nProvider>
    )

    const { rerender } = render(wrap(wsAPartial, reloadAlpha))
    expect(screen.getByRole('status', { name: 'Loading team members' })).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'Team members' })).not.toBeInTheDocument()
    await waitFor(() => expect(reloadAlpha).toHaveBeenCalledTimes(1))

    // Switch to workspace Beta while Alpha's roster refresh is still in flight.
    rerender(wrap(wsBPartial, reloadBeta))
    await waitFor(() => expect(reloadBeta).toHaveBeenCalledTimes(1))
    expect(screen.getByRole('status', { name: 'Loading team members' })).toBeInTheDocument()

    // Alpha's stale refresh settles late and must NOT clear Beta's loading state or leak Alpha's roster.
    resolveAlpha()
    await Promise.resolve()
    expect(screen.getByRole('status', { name: 'Loading team members' })).toBeInTheDocument()
    expect(screen.queryByText(wsATeammate.displayName)).not.toBeInTheDocument()

    // Beta's full bootstrap resolves and renders Beta's full roster.
    resolveBeta()
    rerender(wrap(wsBFull, reloadBeta))
    await waitFor(() => expect(screen.getByRole('list', { name: 'Team members' })).toBeVisible())
    expect(screen.getByText('Viewer', { selector: 'strong' })).toBeVisible()
    expect(screen.getByText('Bob Beta', { selector: 'strong' })).toBeVisible()
    expect(screen.queryByText(wsATeammate.displayName)).not.toBeInTheDocument()
  })
})

// A create the server confirmed (201) is done, whatever the follow-up workspace refresh does: on a large or busy
// workspace that refresh is a full metadata bootstrap that can hang or answer 503. Each action must open or keep
// its result and never report the confirmed write as a failure.
describe('team creates after a confirmed write, with a slow or busy refresh', () => {
  const created: FlowDocument = { id: 'doc-new', title: '', slugId: 'untitled-1', content: '', creator: viewer, teamIds: ['team-1'], projectIds: [], subscriberIds: [], favorite: false, revisions: [], createdAt: '2026-09-07T00:00:00Z', updatedAt: '2026-09-07T00:00:00Z' }
  const refreshes = {
    'a refresh that never answers': () => vi.fn(() => new Promise<void>(() => {})),
    'a refresh that answers 503': () => vi.fn(async () => { throw new ApiError('Workspace snapshot is busy; retry later', 503) }),
  }
  let errors: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    localStorage.clear()
    window.history.replaceState(null, '', '/')
    for (const mock of Object.values(api)) mock.mockReset().mockResolvedValue(undefined)
    api.fetchTeamResources.mockResolvedValue({ resources: [], sections: [] })
    api.createDocument.mockResolvedValue(created)
    api.pinTeamResource.mockImplementation(async (teamId: string, input: Record<string, unknown>) => ({ id: 'resource-1', teamId, position: 0, createdAt: '', updatedAt: '', sectionId: '', resourceId: '', ...input }))
    errors = vi.spyOn(toast, 'error')
  })
  afterEach(() => { errors.mockRestore() })

  for (const [name, makeRefresh] of Object.entries(refreshes)) {
    it(`Documents → New document opens the document with ${name}`, async () => {
      const user = userEvent.setup(), onNavigate = vi.fn(), onReload = makeRefresh()
      renderPage('documents', { documents: [] }, onReload, onNavigate)
      await user.click(screen.getByRole('button', { name: 'Create document' }))
      await waitFor(() => expect(onNavigate).toHaveBeenCalledWith(expect.stringContaining('/document/untitled-1')))
      expect(api.createDocument).toHaveBeenCalledTimes(1)
      await waitFor(() => expect(onReload).toHaveBeenCalled())
      await new Promise(resolve => setTimeout(resolve, 20))
      expect(errors).not.toHaveBeenCalled()
      expect(screen.getByRole('button', { name: 'Create document' })).toBeEnabled()
    })

    it(`Team resources → New document opens and pins the document with ${name}`, async () => {
      const user = userEvent.setup(), onNavigate = vi.fn(), onReload = makeRefresh()
      renderPage('overview', { documents: [] }, onReload, onNavigate)
      await user.click(await screen.findByRole('button', { name: 'Add resources' }))
      await user.click(await screen.findByRole('menuitem', { name: 'New document' }))
      await waitFor(() => expect(onNavigate).toHaveBeenCalledWith(expect.stringContaining('/document/untitled-1')))
      await waitFor(() => expect(api.pinTeamResource).toHaveBeenCalledWith('team-1', expect.objectContaining({ resourceType: 'document', resourceId: 'doc-new' })))
      expect(api.createDocument).toHaveBeenCalledTimes(1)
      await new Promise(resolve => setTimeout(resolve, 20))
      expect(errors).not.toHaveBeenCalled()
    })

    it(`Team resources → New link… adds the link with ${name}`, async () => {
      const user = userEvent.setup(), onReload = makeRefresh()
      renderPage('overview', {}, onReload)
      await user.click(await screen.findByRole('button', { name: 'Add resources' }))
      await user.click(await screen.findByRole('menuitem', { name: 'New link…' }))
      const dialog = await screen.findByRole('dialog', { name: 'Add link to team' })
      await user.type(within(dialog).getByRole('textbox', { name: 'URL' }), 'https://example.com/runbook')
      await user.click(within(dialog).getByRole('button', { name: 'Add link' }))
      await waitFor(() => expect(api.pinTeamResource).toHaveBeenCalledWith('team-1', expect.objectContaining({ resourceType: 'link', url: 'https://example.com/runbook' })))
      expect(screen.queryByRole('dialog', { name: 'Add link to team' })).not.toBeInTheDocument()
      await new Promise(resolve => setTimeout(resolve, 20))
      expect(errors).not.toHaveBeenCalled()
    })
  }
})

it('indexes overview members once', () => {
  const users = [viewer]
  const scans = vi.spyOn(users, 'find')
  renderOverview({ users })
  expect(scans).not.toHaveBeenCalled()
})
it('shows the first renamed member in the overview', () => {
  renderOverview({ users: [{ ...viewer, displayName: 'Renamed' }, viewer] })
  expect(screen.getByLabelText('Renamed', { selector: 'a' })).toBeVisible()
})
