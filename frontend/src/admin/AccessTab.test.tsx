import { act, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { json, mockFetch, renderWithQuery } from '@/test/render';
import type { Token } from '@/lib/types';
import { AccessTab } from './AccessTab';

const old: Token = {
  id: 'oldrevoked', kind: 'user', user: 'bob', models: ['*'], warm: [], created_at: '2026-12-01T00:00:00Z',
  revoked_at: '2026-12-02T00:00:00Z', revoked_by: 'admin', state: 'revoked',
};
const fresh: Token = {
  id: 'newtoken01', kind: 'gateway', gateway: 'litellm', models: ['small'], warm: ['small'],
  created_at: '2026-12-30T00:00:00Z', state: 'active',
};

afterEach(() => vi.unstubAllGlobals());

function tokenRows() {
  const table = screen.getByRole('table', { name: 'API tokens' });
  return within(table).getAllByRole('row').slice(1).map((r) => r.textContent ?? '');
}

describe('AccessTab', () => {
  it('sends the chosen models and shows the new token, whatever the filters', async () => {
    let list = [old];
    const calls = mockFetch({
      'GET /admin/tokens': () => json({ tokens: list }),
      'GET /admin/leases': () => json({ leases: [] }),
      'POST /admin/tokens': () => {
        list = [fresh, old];
        return json({ secret: 'htcllm_SECRET', token: fresh }, 201);
      },
    });
    const user = userEvent.setup();
    renderWithQuery(<AccessTab models={['fake', 'small']} />);

    // Only a revoked token: the active ones are none.
    await waitFor(() => expect(tokenRows()[0]).toContain('No rows match the filter'));
    // Someone looks at revoked tokens and filters them.
    await user.selectOptions(screen.getByLabelText('State'), 'revoked');
    await user.type(screen.getByLabelText('Filter tokens'), 'bob');
    expect(tokenRows()[0]).toContain('oldrevoked');

    await user.selectOptions(screen.getByLabelText('Kind'), 'gateway');
    await user.type(screen.getByLabelText('Gateway name'), 'litellm');
    await user.selectOptions(screen.getByLabelText('Models'), 'chosen');
    await user.click(screen.getByRole('button', { name: /Models it may use/ }));
    await user.click(screen.getByRole('checkbox', { name: 'small' }));
    await user.selectOptions(screen.getByLabelText('May warm'), 'chosen');
    await user.click(screen.getByRole('button', { name: /Models it may keep warm/ }));
    const warm = screen.getByRole('group', { name: 'Models it may keep warm' });
    // Only the models the token may use can be kept warm.
    expect(within(warm).getAllByRole('checkbox').map((c) => c.parentElement?.textContent)).toEqual(['small']);
    await user.click(within(warm).getByRole('checkbox', { name: 'small' }));
    await user.click(screen.getByRole('button', { name: 'Create token' }));

    await waitFor(() => expect(screen.getByText('htcllm_SECRET')).toBeInTheDocument());
    const post = calls.find((c) => c.method === 'POST');
    expect(post?.body).toEqual({ kind: 'gateway', gateway: 'litellm', models: ['small'], warm: ['small'] });

    // The new token is listed at once, with the filters set to show it, and
    // the list is read again.
    expect(screen.getByLabelText('State')).toHaveValue('active');
    expect(screen.getByLabelText('Filter tokens')).toHaveValue('');
    expect(tokenRows()).toHaveLength(1);
    expect(tokenRows()[0]).toContain('newtoken01');
    await waitFor(() => expect(calls.filter((c) => c.method === 'GET' && c.url === '/admin/tokens')).toHaveLength(2));
    expect(screen.getByLabelText('State')).toHaveDisplayValue('Active (1)');

    // The secret never reaches the address or storage.
    expect(window.location.href).not.toContain('SECRET');
    expect(JSON.stringify({ ...localStorage })).not.toContain('SECRET');

    // Closing the box forgets the secret.
    await user.click(screen.getByRole('button', { name: 'Hide the token' }));
    expect(screen.queryByText('htcllm_SECRET')).not.toBeInTheDocument();
  });

  it('copies the secret', async () => {
    mockFetch({
      'GET /admin/tokens': () => json({ tokens: [] }),
      'GET /admin/leases': () => json({ leases: [] }),
      'POST /admin/tokens': () => json({ secret: 'htcllm_COPYME', token: { ...fresh, kind: 'user', user: 'alice', gateway: undefined } }, 201),
    });
    const user = userEvent.setup();
    // After setup, which puts in a clipboard of its own.
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('isSecureContext', true);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    renderWithQuery(<AccessTab models={['fake']} />);
    await user.type(screen.getByLabelText('User'), 'alice');
    await user.click(screen.getByRole('button', { name: 'Create token' }));
    await user.click(await screen.findByRole('button', { name: 'Copy' }));
    expect(writeText).toHaveBeenCalledWith('htcllm_COPYME');
    expect(screen.getByText('Copied')).toBeInTheDocument();
  });

  it('sends every model as no list at all', async () => {
    const calls = mockFetch({
      'GET /admin/tokens': () => json({ tokens: [] }),
      'GET /admin/leases': () => json({ leases: [] }),
      'POST /admin/tokens': () => json({ secret: 'htcllm_X', token: { ...fresh, kind: 'user', user: 'alice' } }, 201),
    });
    const user = userEvent.setup();
    renderWithQuery(<AccessTab models={['fake', 'small']} />);
    await user.type(screen.getByLabelText('User'), 'alice');
    await user.selectOptions(screen.getByLabelText('May warm'), 'every');
    await user.selectOptions(screen.getByLabelText('Expires'), '30');
    await user.click(screen.getByRole('button', { name: 'Create token' }));
    await screen.findByText('htcllm_X');
    expect(calls.find((c) => c.method === 'POST')?.body).toEqual({ kind: 'user', user: 'alice', warm: ['*'], expires_in: 2592000 });
  });

  it('says when tokens cannot be managed here', async () => {
    mockFetch({
      'GET /admin/tokens': () => new Response('denied', { status: 403 }),
      'GET /admin/leases': () => new Response('denied', { status: 403 }),
    });
    renderWithQuery(<AccessTab models={[]} />);
    expect(await screen.findByText('You may not manage API tokens.')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Create token' })).not.toBeInTheDocument();
    await act(async () => {});
  });

  it('will not make a token that never ends from blank days', async () => {
    const calls = mockFetch({
      'GET /admin/tokens': () => json({ tokens: [] }),
      'GET /admin/leases': () => json({ leases: [] }),
      'POST /admin/tokens': () => json({ secret: 'htcllm_X', token: { ...fresh, kind: 'user', user: 'alice' } }, 201),
    });
    const user = userEvent.setup();
    renderWithQuery(<AccessTab models={['fake']} />);
    await user.type(screen.getByLabelText('User'), 'alice');
    await user.selectOptions(screen.getByLabelText('Expires'), 'other');
    const create = screen.getByRole('button', { name: 'Create token' });
    expect(create).toBeDisabled();
    expect(screen.getByText('Enter a number of days above zero.')).toBeInTheDocument();
    await user.type(screen.getByLabelText('Days'), '0');
    expect(create).toBeDisabled();
    await user.clear(screen.getByLabelText('Days'));
    await user.type(screen.getByLabelText('Days'), '2');
    expect(create).toBeEnabled();
    await user.click(create);
    await screen.findByText('htcllm_X');
    expect(calls.find((c) => c.method === 'POST')?.body).toMatchObject({ expires_in: 2 * 86400 });
  });
});
