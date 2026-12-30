import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { json, mockFetch, renderWithQuery } from '@/test/render';
import type { Stats, Token } from '@/lib/types';
import { AdminPage } from './AdminPage';

const now = new Date().toISOString();
const dist = { count: 0, p50: null, p90: null, p99: null };
const stats: Stats = {
  generated_at: now, started_at: now, window: 'hour', window_start: now, half_life_seconds: 3600,
  models: [{
    name: 'fake', min_workers: 0, max_workers: 1, workers: { in_service: 1 }, slots: 4, running: 0,
    queued: { interactive: 0, batch: 0 }, demand_gpus: { interactive: 0, batch: 0 }, capacity_gpus: 1,
    recent_requests_per_minute: 0, since: now, requests: 0, failed: 0,
    time_to_first_token: dist, queue_wait: dist, startup: dist,
    series: { step_seconds: 30, t: [], requests_per_minute: [], ttft_p50_seconds: [], queued: [] },
  }],
  deployments: [], workers: [], usage: { since: now, rows: [] },
};
const token: Token = { id: 'tok1', kind: 'user', user: 'alice', models: ['*'], warm: [], created_at: now, state: 'active' };

afterEach(() => {
  vi.unstubAllGlobals();
  history.replaceState(null, '', '#');
});

describe('AdminPage', () => {
  it('keeps a new token on screen while another tab is looked at', async () => {
    const calls = mockFetch({
      'GET /ui/api/stats': () => json(stats),
      'GET /admin/tokens': () => json({ tokens: [token] }),
      'GET /admin/leases': () => json({ leases: [] }),
      'POST /admin/tokens': () => json({ secret: 'htcllm_KEEPME', token }, 201),
    });
    const user = userEvent.setup();
    renderWithQuery(<AdminPage />);
    await screen.findByRole('cell', { name: 'fake' });
    // Tokens are read only once the tab is opened.
    expect(calls.some((c) => c.url.startsWith('/admin/'))).toBe(false);

    await user.click(screen.getByRole('tab', { name: 'Access' }));
    await user.type(await screen.findByLabelText('User'), 'alice');
    await user.click(screen.getByRole('button', { name: 'Create token' }));
    await screen.findByText('htcllm_KEEPME');

    await user.click(screen.getByRole('tab', { name: 'Models' }));
    expect(screen.getByText('htcllm_KEEPME')).not.toBeVisible();
    const reads = calls.filter((c) => c.url === '/admin/tokens' && c.method === 'GET').length;
    await user.click(screen.getByRole('tab', { name: 'Access' }));
    expect(screen.getByText('htcllm_KEEPME')).toBeVisible();
    // Coming back reads the list again.
    await waitFor(() => expect(calls.filter((c) => c.url === '/admin/tokens' && c.method === 'GET').length).toBeGreaterThan(reads));
  });
});
