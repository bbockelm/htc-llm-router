'use client';

import { useQuery } from '@tanstack/react-query';
import { useMemo, useState } from 'react';
import { Column, Table } from '@/components/Table';
import { getPublicStatus } from '@/lib/api';
import { compact, num, secs, when } from '@/lib/format';
import type { PublicModel, PublicStatus } from '@/lib/types';

const REFRESH_MS = 30000;
const RANK = { ready: 0, starting: 1, asleep: 2, unavailable: 3 };
type Range = 'last_24_hours' | 'last_7_days';

function about(v: number): string {
  return 'about ' + secs(Math.max(60, Math.round(v / 60) * 60));
}

export function stateText(m: PublicModel): string {
  if (m.state === 'ready') return 'Ready';
  if (m.state === 'starting') {
    if (m.starts_in_seconds === null) return 'Starting';
    if (m.waiting_for_gpu) return 'Waiting for a GPU, then ' + about(m.starts_in_seconds);
    if (m.starts_in_seconds < 30) return 'Starting, any moment now';
    return 'Starting, ' + about(m.starts_in_seconds) + ' left';
  }
  if (m.state === 'unavailable') return 'Unavailable';
  const usual = m.usual_startup_seconds === null ? '' : ' (takes ' + about(m.usual_startup_seconds) + ')';
  return 'Asleep: starts on the first request' + usual;
}

function StateCell({ m }: { m: PublicModel }) {
  const cls = 'status' + (m.state === 'ready' ? ' good' : m.state === 'starting' ? ' warning' : '');
  return <span className={cls}>{stateText(m)}</span>;
}

const modelColumns: Column<PublicModel>[] = [
  { label: 'Model', value: (m) => m.name },
  { label: 'Description', value: (m) => m.description || null, wrap: true },
  { label: 'Status', value: (m) => RANK[m.state] * 1e9 + (m.starts_in_seconds || 0), text: stateText, cell: (m) => <StateCell m={m} />, wrap: true },
  { label: 'Copies ready', value: (m) => m.copies_ready, num: true },
  { label: 'Copies starting', value: (m) => m.copies_starting, num: true },
  { label: 'GPU', value: (m) => m.gpus.join(', ') || null, wrap: true },
  { label: 'Context (tokens)', value: (m) => m.context_length, text: (m) => num(m.context_length, 0), num: true },
  { label: 'Requests running', value: (m) => m.requests_running, num: true },
  { label: 'Waiting, interactive', value: (m) => m.requests_waiting.interactive, num: true },
  { label: 'Waiting, batch', value: (m) => m.requests_waiting.batch, num: true },
];

function useColumns(win: Range): Column<PublicModel>[] {
  return useMemo(() => [
    { label: 'Model', value: (m) => m.name },
    { label: 'Requests', value: (m) => m[win].requests, text: (m) => compact(m[win].requests), num: true },
    { label: 'Prompt tokens', value: (m) => m[win].prompt_tokens, text: (m) => compact(m[win].prompt_tokens), num: true },
    { label: 'Output tokens', value: (m) => m[win].output_tokens, text: (m) => compact(m[win].output_tokens), num: true },
    { label: 'GPU-hours', value: (m) => m[win].gpu_hours, text: (m) => num(m[win].gpu_hours, 1), num: true },
    {
      label: 'First token, median', num: true, value: (m) => m[win].median_time_to_first_token_seconds,
      text: (m) => secs(m[win].median_time_to_first_token_seconds),
    },
    {
      label: 'Output speed, median (tokens/s)', num: true, value: (m) => m[win].median_output_tokens_per_second,
      text: (m) => num(m[win].median_output_tokens_per_second, 0),
    },
  ], [win]);
}

function sinceNote(d: PublicStatus | undefined, win: Range): string {
  if (!d || !d.models.length) return '';
  const w = d.models[0][win];
  const start = new Date(d.generated_at).getTime() - (win === 'last_7_days' ? 7 : 1) * 86400000;
  const parts: string[] = [];
  if (new Date(w.measured_since).getTime() > start + 60000) parts.push(`Requests, first token and output speed count from ${when(w.measured_since)}.`);
  if (new Date(w.usage_since).getTime() > start + 60000) parts.push(`Tokens and GPU-hours count from ${when(w.usage_since)}.`);
  return parts.join(' ');
}

function Tiles({ d }: { d: PublicStatus }) {
  let ready = 0, running = 0, waiting = 0, day = 0;
  for (const m of d.models) {
    if (m.state === 'ready') ready++;
    running += m.requests_running;
    waiting += m.requests_waiting.interactive + m.requests_waiting.batch;
    day += m.last_24_hours.requests;
  }
  const tiles: [string, string][] = [
    ['Models ready', `${num(ready, 0)} of ${num(d.models.length, 0)}`],
    ['Requests running', num(running, 0)],
    ['Requests waiting', num(waiting, 0)],
    ['Requests, last 24 hours', compact(day)],
  ];
  return (
    <div className="tiles">
      {tiles.map(([label, value]) => (
        <div className="tile" key={label}>
          <div className="label">{label}</div>
          <div className="value">{value}</div>
        </div>
      ))}
    </div>
  );
}

// PublicPage is the status anyone may see: models, and their use.
export function PublicPage() {
  const q = useQuery({ queryKey: ['public'], queryFn: getPublicStatus, refetchInterval: REFRESH_MS });
  const d = q.data;
  const [mq, setMq] = useState('');
  const [uq, setUq] = useState('');
  const [win, setWin] = useState<Range>('last_24_hours');
  const useCols = useColumns(win);
  const empty = d ? 'No models are offered.' : 'Loading…';

  return (
    <>
      <header>
        <h1>Model status</h1>
        <div className="filters">
          {d && <span className="muted">Updated {new Date(d.generated_at).toLocaleTimeString()}</span>}
          <span className="error" role="alert">{q.error ? 'Cannot load: ' + q.error.message : ''}</span>
        </div>
        {d && <Tiles d={d} />}
      </header>
      <main>
        <h2>Models</h2>
        <div className="filters">
          <input type="search" placeholder="Filter models" aria-label="Filter models" value={mq} onChange={(e) => setMq(e.target.value)} />
        </div>
        <Table rows={d?.models ?? []} columns={modelColumns} rowKey={(m) => m.name} search={mq} showCount empty={empty} label="Models" />
        <details className="how">
          <summary>How to read</summary>
          <ul>
            <li><span className="status good">Ready</span> The model answers requests now.</li>
            <li><span className="status warning">Starting</span> A copy of the model is loading. The time left is an estimate.</li>
            <li><span className="status">Asleep</span> No copy is running. The first request starts one.</li>
            <li>Startup times count from when a GPU is free.</li>
            <li>Context: the most tokens, prompt and output together, that one request can hold.</li>
          </ul>
        </details>

        <h2>Use</h2>
        <div className="filters">
          <label>Time range
            <select value={win} onChange={(e) => setWin(e.target.value as Range)}>
              <option value="last_24_hours">Last 24 hours</option>
              <option value="last_7_days">Last 7 days</option>
            </select>
          </label>
          <input type="search" placeholder="Filter models" aria-label="Filter models by use" value={uq} onChange={(e) => setUq(e.target.value)} />
        </div>
        <p className="note">{sinceNote(d, win)}</p>
        <Table rows={d?.models ?? []} columns={useCols} rowKey={(m) => m.name} search={uq} sort={1} desc showCount
          empty={empty} label="Use" />
        <details className="how">
          <summary>How to read</summary>
          <ul>
            <li>GPU-hours: GPU time spent on requests, in hours of the model&apos;s usual GPU.</li>
            <li>First token: the median time from a request starting to run to its first output, for streamed requests.</li>
            <li>Output speed: the median tokens per second of each streamed answer after its first token.</li>
          </ul>
        </details>
      </main>
    </>
  );
}
