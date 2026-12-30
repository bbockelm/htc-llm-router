import { screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { json, mockFetch, renderWithQuery } from '@/test/render';
import type { PublicModel, PublicTotals } from '@/lib/types';
import { PublicPage } from './PublicPage';

const totals = (requests: number): PublicTotals => ({
  measured_since: '2026-12-01T00:00:00Z', usage_since: '2026-12-01T00:00:00Z', requests,
  prompt_tokens: 1000, output_tokens: 500, gpu_hours: 2, median_time_to_first_token_seconds: 0.5,
  median_output_tokens_per_second: 40,
});
const model = (p: Partial<PublicModel>): PublicModel => ({
  name: 'm', description: '', context_length: 8192, gpus: ['NVIDIA H100'], state: 'ready', copies_ready: 1,
  copies_starting: 0, starts_in_seconds: null, waiting_for_gpu: false, usual_startup_seconds: 300,
  requests_running: 0, requests_waiting: { interactive: 0, batch: 0 }, last_24_hours: totals(10), last_7_days: totals(70),
  ...p,
});

afterEach(() => vi.unstubAllGlobals());

describe('PublicPage', () => {
  it('shows each model, its state and its use', async () => {
    const calls = mockFetch({
      'GET /public/api/status': () => json({
        generated_at: new Date().toISOString(),
        models: [
          model({ name: 'ready-one', description: 'Ready now', requests_running: 2 }),
          model({ name: 'big', state: 'starting', starts_in_seconds: 600, copies_ready: 0, copies_starting: 1, last_24_hours: totals(3) }),
          model({ name: 'sleepy', state: 'asleep', copies_ready: 0, gpus: [] }),
        ],
      }),
    });
    const user = userEvent.setup();
    renderWithQuery(<PublicPage />);
    const models = await screen.findByRole('table', { name: 'Models' });
    expect(await within(models).findByText('ready-one')).toBeInTheDocument();
    expect(within(models).getByText('Ready')).toBeInTheDocument();
    expect(within(models).getByText('Starting, about 10 min left')).toBeInTheDocument();
    expect(within(models).getByText('Asleep: starts on the first request (takes about 5 min)')).toBeInTheDocument();
    expect(screen.getByText('1 of 3')).toBeInTheDocument();
    // It reads only the public status.
    expect(calls.every((c) => c.url === '/public/api/status')).toBe(true);

    // Use is sorted by requests, and follows the time range.
    const use = screen.getByRole('table', { name: 'Use' });
    const first = () => within(use).getAllByRole('row')[1].textContent;
    expect(first()).toContain('ready-one');
    expect(first()).toContain('10');
    await user.selectOptions(screen.getByLabelText('Time range'), 'last_7_days');
    expect(first()).toContain('70');

    // Tables filter.
    await user.type(screen.getByLabelText('Filter models'), 'sleep');
    expect(within(models).getAllByRole('row')).toHaveLength(2);
    expect(screen.getByText('1 of 3 rows')).toBeInTheDocument();
  });

  it('says when the status cannot be had', async () => {
    mockFetch({ 'GET /public/api/status': () => new Response('', { status: 503 }) });
    renderWithQuery(<PublicPage />);
    expect(await screen.findByText('Cannot load: the status is not available right now')).toBeInTheDocument();
  });
});
