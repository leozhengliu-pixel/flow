import { clearSessionCaches } from '@/lib/session-cache-registry';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '@/lib/api-client';
import { ConnectorDialog } from './connector-dialog';
import { ApplicationPolicySettings, DataPrivacyDialog } from './application-policy-settings';
import type { WorkspaceSettings } from '@/types/flow';

const { request } = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock('@/lib/api-client', async original => ({ ...await original<typeof import('@/lib/api-client')>(), request, jsonRequest: (method: string, body: unknown) => ({ method, body: JSON.stringify(body) }) }));
vi.mock('@/lib/toast', () => ({ toast: { error: vi.fn(), loading: vi.fn(), dismiss: vi.fn() } }));

describe('application settings behavior', () => {
  beforeEach(() => { vi.clearAllMocks(); request.mockResolvedValue([]); });
  it('sends a scope-bound administrator decision for a pending application', async () => {
    const policy = { id: 'client', name: 'Review assistant', kind: 'oauth', status: 'pending', shared: true, scopes: ['read'] };
    request.mockResolvedValue([policy]);
    render(<ApplicationPolicySettings admin />);
    fireEvent.click(await screen.findByRole('button', { name: 'Approve' }));
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ ...policy, status: 'approved' }) })));
  });
  it('does not let a member approve or share a personal connector', async () => {
    request.mockResolvedValue([{ id: 'mcp', name: 'Personal connector', kind: 'mcp', status: 'pending', shared: false, url: 'https://example.test/mcp' }]);
    render(<ApplicationPolicySettings admin={false} />);
    await screen.findByText('Personal connector');
    expect(screen.queryByRole('button', { name: 'Approve' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Add connector' }));
    fireEvent.click(await screen.findByRole('option', {name:'Custom URL…'}));
    fireEvent.click(screen.getByRole('button', {name:'Advanced…'}));
    expect(screen.queryByLabelText('Workspace connector')).not.toBeInTheDocument();
    // A member names nothing here: the connector takes its host name until the server reports one.
    expect(screen.queryByLabelText('Name')).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Connector URL'), { target: { value: 'https://example.test/mcp' } });
    fireEvent.submit(screen.getByLabelText('Connector URL').closest('form')!);
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ body: expect.stringContaining('"status":"pending"') })));
  });
  async function submitConnectorWithHeaders() {
    render(<ApplicationPolicySettings admin={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Add connector' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Custom URL…' }));
    fireEvent.click(screen.getByRole('button', { name: 'Advanced…' }));
    const url = screen.getByLabelText('Connector URL');
    fireEvent.change(url, { target: { value: 'https://example.test/mcp' } });
    fireEvent.change(screen.getByLabelText('Header name'), { target: { value: 'X-Example' } });
    fireEvent.change(screen.getByLabelText('Header value'), { target: { value: 'invented-header' } });
    fireEvent.submit(url.closest('form')!);
    return url;
  }
  it.each([
    [400, 'Invalid authentication header'],
    [403, 'Connector is not allowed'],
    [503, 'Connector credential encryption is not configured'],
  ] as const)('registers normally after removing a refused header (%i)', async (status, message) => {
    const paths: string[] = [];
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      paths.push(path);
      if (paths.length === 1) throw new ApiError(message, status, message);
      return { id: 'registered', saved: true };
    });
    const url = await submitConnectorWithHeaders();
    expect(await screen.findByRole('alert')).toHaveTextContent(message);
    fireEvent.click(screen.getByRole('button', { name: 'Remove header' }));
    fireEvent.submit(url.closest('form')!);
    await waitFor(() => expect(screen.queryByLabelText('Connector URL')).not.toBeInTheDocument());
    expect(paths).toEqual(['/api/application-policies', '/api/application-policies']);
    const [refused, retry] = request.mock.calls.filter(([, init]) => init?.method === 'PUT').map(([, init]) => JSON.parse(init.body));
    expect(retry.id).toMatch(/^mcp_.+/);
    expect(retry.id).not.toBe(refused.id);
    expect(retry).not.toHaveProperty('headers');
  });
  it.each([Error, TypeError])('retries a headerless registration with the same ID after %s', async (Failure) => {
    const ids: string[] = [];
    request.mockImplementation(async (path: string, init: RequestInit) => {
      expect(path).toBe('/api/application-policies');
      const body = JSON.parse(String(init.body));
      expect(body).not.toHaveProperty('headers');
      ids.push(body.id);
      if (ids.length === 1) throw new Failure('Save interrupted');
      return { id: body.id };
    });
    const close = vi.fn();
    render(<ConnectorDialog initial={{ name: '', url: 'https://example.test/mcp' }} admin={false} onSaved={async () => {}} onClose={close} />);
    const form = screen.getByLabelText('Connector URL').closest('form')!;
    fireEvent.submit(form);
    expect(await screen.findByRole('alert')).toHaveTextContent('Save interrupted');
    fireEvent.submit(form);
    await waitFor(() => expect(close).toHaveBeenCalledOnce());
    expect(ids).toEqual([expect.stringMatching(/^mcp_.+/), ids[0]]);
    expect(request).toHaveBeenCalledTimes(2);
  });
  it('rotates the connector ID when registration fields change', async () => {
    const ids: string[] = [];
    request.mockImplementation(async (_path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      ids.push(JSON.parse(String(init.body)).id);
      throw new Error('Interrupted ' + ids.length);
    });
    const url = await submitConnectorWithHeaders();
    await screen.findByText('Interrupted 1');
    const retry = async (field: string, value: string) => {
      fireEvent.change(screen.getByLabelText(field), { target: { value } });
      fireEvent.submit(url.closest('form')!);
      await screen.findByText('Interrupted ' + ids.length);
    };
    await retry('Connector URL', 'https://example.test/corrected');
    await retry('Connector URL', ' https://example.test/corrected ');
    await retry('Header value', 'updated');
    await retry('Connector URL', 'https://example.test/another');
    expect(ids[1]).not.toBe(ids[0]);
    expect(ids[2]).toBe(ids[1]);
    expect(ids[3]).toBe(ids[2]);
    expect(new Set(ids).size).toBe(3);
  });
  it('still clears the header if a refusal follows an interrupted registration', async () => {
    const ids: string[] = [];
    const clear = vi.fn();
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      const body = JSON.parse(String(init.body));
      if (path.endsWith('/headers')) {
        clear(path, body);
        return { saved: true };
      }
      ids.push(body.id);
      if (ids.length === 1) throw new Error('Save interrupted');
      if (ids.length === 2) throw new ApiError('Connector is not allowed', 403);
      return { id: body.id };
    });
    const url = await submitConnectorWithHeaders();
    expect(await screen.findByRole('alert')).toHaveTextContent('Save interrupted');
    fireEvent.submit(url.closest('form')!);
    await screen.findByText('Connector is not allowed');
    fireEvent.click(screen.getByRole('button', { name: 'Remove header' }));
    fireEvent.submit(url.closest('form')!);
    await waitFor(() => expect(screen.queryByLabelText('Connector URL')).not.toBeInTheDocument());
    expect(ids).toEqual([expect.stringMatching(/^mcp_.+/), ids[0], expect.stringMatching(/^mcp_.+/)]);
    expect(ids[2]).not.toBe(ids[0]);
    expect(clear).toHaveBeenCalledExactlyOnceWith(`/api/application-policies/${ids[0]}/headers`, { headers: {} });
  });
  it.each(['registration', 'headers', 'connection'])('checks the connector session after %s', async step => {
    const paths: string[] = [];
    const stages = ['registration', 'headers', 'connection'];
    request.mockImplementation(async (path: string) => {
      if (stages[paths.length] === step) clearSessionCaches();
      paths.push(path);
      return { id: 'connector', saved: true, connected: false };
    });
    render(<ConnectorDialog initial={{ name: '', url: 'https://example.test/mcp' }} admin={false} connect onSaved={async () => {}} onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('button', { name: 'Advanced…' }));
    fireEvent.change(screen.getByLabelText('Header name'), { target: { value: 'X-Example' } });
    fireEvent.change(screen.getByLabelText('Header value'), { target: { value: 'sample' } });
    await act(async () => { fireEvent.submit(screen.getByLabelText('Connector URL').closest('form')!); });
    expect(paths).toEqual(['/api/application-policies', '/api/application-policies/connector/headers', '/api/application-policies/connector/connect'].slice(0, stages.indexOf(step) + 1));
  });

  it('checks the session after clearing headers on a registration retry', async () => {
    const writes: string[] = [];
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      writes.push(path);
      if (writes.length === 1) throw new Error('Save interrupted');
      clearSessionCaches();
      return { saved: true };
    });
    const url = await submitConnectorWithHeaders();
    await screen.findByText('Save interrupted');
    fireEvent.click(screen.getByRole('button', { name: 'Remove header' }));
    await act(async () => { fireEvent.submit(url.closest('form')!); });
    expect(writes).toEqual(['/api/application-policies', expect.stringMatching(/\/headers$/)]);
  });

  it('clears the last header before retrying a connector check', async () => {
    const checks: unknown[] = [];
    let stored: unknown;
    request.mockImplementation(async (path: string, init: RequestInit) => {
      if (init.method === 'PUT') {
        stored = JSON.parse(String(init.body)).headers;
        if (path === '/api/application-policies') return { id: 'connector', headersSaved: true };
        expect(path).toBe('/api/application-policies/connector/headers');
        return { saved: true };
      }
      checks.push(stored);
      if (checks.length === 1) throw new Error('Check interrupted');
      return { connected: true };
    });
    const close = vi.fn();
    render(<ConnectorDialog initial={{ name: '', url: 'https://example.test/mcp' }} admin={false} connect onSaved={async () => {}} onClose={close} />);
    fireEvent.click(screen.getByRole('button', { name: 'Advanced…' }));
    fireEvent.change(screen.getByLabelText('Header name'), { target: { value: 'X-Example' } });
    fireEvent.change(screen.getByLabelText('Header value'), { target: { value: 'sample' } });
    const form = screen.getByLabelText('Connector URL').closest('form')!;
    fireEvent.submit(form);
    expect(await screen.findByRole('alert')).toHaveTextContent('Check interrupted');
    fireEvent.click(screen.getByRole('button', { name: 'Remove header' }));
    fireEvent.submit(form);
    await waitFor(() => expect(close).toHaveBeenCalledOnce());
    expect(checks).toEqual([{ 'X-Example': 'sample' }, {}]);
  });
  it('keeps the dialog open until an older server saves the headers', async () => {
    const paths: string[] = [];
    let saved = false;
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      paths.push(path);
      const { headers, ...policy } = JSON.parse(String(init.body));
      if (path === '/api/application-policies') return policy;
      if (paths.length === 2) throw new Error('Header save failed');
      saved = headers?.['X-Example'] === 'invented-header';
      return { saved };
    });
    const url = await submitConnectorWithHeaders();
    await waitFor(() => expect(paths).toHaveLength(2));
    expect(await screen.findByRole('alert')).toHaveTextContent('Header save failed');
    fireEvent.submit(url.closest('form')!);
    await waitFor(() => expect(screen.queryByLabelText('Connector URL')).not.toBeInTheDocument());
    expect(saved).toBe(true);
    expect(paths[1]).toMatch(/^\/api\/application-policies\/mcp_.+\/headers$/);
    expect(paths).toEqual(['/api/application-policies', paths[1], paths[1]]);
  });
  it.each(['unchanged', 'corrected'])('reuses the registration ID when the header value is %s', async mode => {
    const saves: { path: string; id: string; hasHeader: boolean }[] = [];
    let stored: { id: string; headersSaved: boolean } | undefined;
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (init?.method !== 'PUT') return [];
      const { headers, ...policy } = JSON.parse(String(init.body));
      const expected = stored && mode === 'corrected' ? 'updated' : 'invented-header';
      saves.push({ path, id: policy.id, hasHeader: headers?.['X-Example'] === expected });
      if (!stored) {
        stored = { ...policy, id: policy.id, headersSaved: saves[0].hasHeader };
        throw new Error('Save interrupted');
      }
      if (policy.id !== stored.id) throw new Error('Unexpected registration ID');
      return stored;
    });
    const url = await submitConnectorWithHeaders();
    expect(await screen.findByRole('alert')).toHaveTextContent('Save interrupted');
    if (mode === 'corrected') fireEvent.change(screen.getByLabelText('Header value'), { target: { value: 'updated' } });
    fireEvent.submit(url.closest('form')!);
    expect(saves[1]).toEqual(saves[0]);
    await waitFor(() => expect(screen.queryByLabelText('Connector URL')).not.toBeInTheDocument());
    expect(saves).toHaveLength(2);
    expect(saves[0]).toEqual({ path: '/api/application-policies', id: expect.stringMatching(/^mcp_.+/), hasHeader: true });
  });
  it('names the validation error under the URL field instead of a native bubble', async () => {
    render(<ApplicationPolicySettings admin={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Add connector' }));
    fireEvent.click(await screen.findByRole('option', { name: 'Custom URL…' }));
    const submit = screen.getByRole('button', { name: 'Add connector', hidden: false });
    expect(submit).toBeEnabled();
    fireEvent.click(submit);
    expect(await screen.findByRole('alert')).toHaveTextContent('Please enter a valid URL starting with http:// or https://.');
    fireEvent.change(screen.getByLabelText('Connector URL'), { target: { value: 'notaurl' } });
    fireEvent.submit(screen.getByLabelText('Connector URL').closest('form')!);
    expect(screen.getByRole('alert')).toHaveTextContent('valid URL');
    expect(request).not.toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT' }));
  });
  it('lets an administrator expose an approved workspace connector to coding sessions', async () => {
    const policy = { id: 'mcp-sourcebot-production', name: 'Sourcebot', kind: 'mcp', status: 'approved', shared: true, url: 'https://hsb.example.net/api/mcp' };
    request.mockResolvedValue([policy]);
    render(<ApplicationPolicySettings admin />);
    fireEvent.click(await screen.findByRole('button', { name: 'Enable for coding sessions' }));
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ ...policy, codingSessions: true }) })));
  });
  it('offers coding sessions only for approved workspace connectors and only to administrators', async () => {
    request.mockResolvedValue([{ id: 'p', name: 'Pending', kind: 'mcp', status: 'pending', shared: true, url: 'https://example.test/mcp' }, { id: 'a', name: 'Approved', kind: 'mcp', status: 'approved', shared: true, codingSessions: true, url: 'https://example.test/mcp' }]);
    const { unmount } = render(<ApplicationPolicySettings admin />);
    expect(await screen.findByRole('button', { name: 'Disable for coding sessions' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Enable for coding sessions' })).not.toBeInTheDocument();
    unmount();
    render(<ApplicationPolicySettings admin={false} />);
    await screen.findByText('Approved');
    expect(screen.queryByRole('button', { name: /coding sessions/ })).not.toBeInTheDocument();
  });
  it('lets a connector owner switch between running tools automatically and asking first', async () => {
    const policy = { id: 'mcp', name: 'Personal connector', kind: 'mcp', status: 'approved', shared: false, url: 'https://example.test/mcp' };
    request.mockResolvedValue([policy]);
    const { unmount } = render(<ApplicationPolicySettings admin={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Ask before running tools' }));
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ ...policy, toolApproval: 'always' }) })));
    unmount();
    request.mockResolvedValue([{ ...policy, toolApproval: 'always' }]);
    render(<ApplicationPolicySettings admin={false} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Run tools automatically' }));
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify(policy) })));
  });
  it('does not offer the tool approval setting of a workspace connector to members', async () => {
    request.mockResolvedValue([{ id: 'w', name: 'Workspace tools', kind: 'mcp', status: 'approved', shared: true, url: 'https://example.test/mcp' }]);
    render(<ApplicationPolicySettings admin={false} />);
    await screen.findByText('Workspace tools');
    expect(screen.queryByRole('button', { name: 'Ask before running tools' })).not.toBeInTheDocument();
  });
  it('lets an administrator treat a connector tool as read-only or as a write', async () => {
    const policy = { id: 'notes', name: 'Notes', kind: 'mcp', status: 'approved', shared: true, url: 'https://example.test/mcp', tools: ['read_notes', 'post_note', 'tidy_notes'], readOnlyTools: ['read_notes'], toolAccess: { tidy_notes: 'read' } };
    request.mockResolvedValue([policy]);
    render(<ApplicationPolicySettings admin />);
    expect(await screen.findByText(/1 tool override/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Tool access…' }));
    const read = screen.getByRole('combobox', { name: 'Access of read_notes' });
    expect(read).toHaveValue('');
    expect(screen.getByRole('option', { name: 'Follow connector: read-only' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Access of post_note' })).toHaveDisplayValue('Follow connector: may change data');
    expect(screen.getByRole('combobox', { name: 'Access of tidy_notes' })).toHaveValue('read');
    fireEvent.change(read, { target: { value: 'write' } });
    fireEvent.change(screen.getByRole('combobox', { name: 'Access of tidy_notes' }), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify({ ...policy, toolAccess: { read_notes: 'write' } }) })));
  });
  it('clears every override when all tools follow the connector again', async () => {
    const policy = { id: 'notes', name: 'Notes', kind: 'mcp', status: 'approved', shared: true, url: 'https://example.test/mcp', tools: ['post_note'], toolAccess: { post_note: 'read' } };
    request.mockResolvedValue([policy]);
    render(<ApplicationPolicySettings admin />);
    fireEvent.click(await screen.findByRole('button', { name: 'Tool access…' }));
    fireEvent.change(screen.getByRole('combobox', { name: 'Access of post_note' }), { target: { value: '' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    const cleared = { id: 'notes', name: 'Notes', kind: 'mcp', status: 'approved', shared: true, url: 'https://example.test/mcp', tools: ['post_note'] };
    await waitFor(() => expect(request).toHaveBeenCalledWith('/api/application-policies', expect.objectContaining({ method: 'PUT', body: JSON.stringify(cleared) })));
  });
  it('does not offer tool access to members', async () => {
    request.mockResolvedValue([{ id: 'mcp', name: 'Personal connector', kind: 'mcp', status: 'approved', shared: false, url: 'https://example.test/mcp', tools: ['post_note'] }]);
    render(<ApplicationPolicySettings admin={false} />);
    await screen.findByText('Personal connector');
    expect(screen.queryByRole('button', { name: 'Tool access…' })).not.toBeInTheDocument();
  });
  it('keeps the privacy editor open when persistence fails', async () => {
    const save = vi.fn().mockRejectedValue(new Error('Save failed'));
    const close = vi.fn();
    render(<DataPrivacyDialog kind="support" settings={{ reduceSupportPersonalInfo: false } as WorkspaceSettings} onSave={save} onClose={close} />);
    fireEvent.click(screen.getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(save).toHaveBeenCalledWith({ reduceSupportPersonalInfo: true }));
    expect(close).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByRole('button', { name: 'Save' })).not.toBeDisabled());
  });
});
