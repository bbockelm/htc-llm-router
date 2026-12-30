'use client';

import { useMemo, useState } from 'react';
import { HowToReadChart, LineChart } from '@/components/LineChart';
import { Column, Table } from '@/components/Table';
import { compact, num, pct, secs, sig, when } from '@/lib/format';
import type { Deployment, Model, Stats, UsageRow, Worker } from '@/lib/types';
import { sinceNote } from './since';

const p = (o: { p50: number | null; p90: number | null } | undefined, k: 'p50' | 'p90') => (o ? o[k] : null);

// allowed names who may use a deployment.
function allowed(d: Deployment): string {
  const parts: string[] = [];
  if (d.allowed_users) parts.push('Users ' + d.allowed_users.join(', '));
  if (d.allowed_gateways) parts.push('Gateways ' + d.allowed_gateways.join(', '));
  return parts.length ? parts.join('; ') : 'Everyone';
}

export function Status({ text }: { text: string }) {
  let cls = 'status';
  if (text === 'In service') cls += ' good';
  else if (text === 'Failing requests' || text === 'Failed' || text === 'Held') cls += ' critical';
  else if (text === 'Waiting for a machine' || text === 'Being removed') cls += ' warning';
  return <span className={cls}>{text}</span>;
}

function Meter({ share }: { share: number }) {
  const w = Math.max(0, Math.min(1, share || 0)) * 100;
  return (
    <span className="meter">
      <span className="track">
        <span className="fill" ref={(el) => { if (el) el.style.width = w + '%'; }} />
      </span>
      {pct(share)}
    </span>
  );
}

const w = (m: Model, k: string) => m.workers[k] ?? 0;

const modelColumns: Column<Model>[] = [
  { label: 'Model', value: (m) => m.name },
  { label: 'In service', value: (m) => w(m, 'in_service'), num: true },
  { label: 'Starting', value: (m) => w(m, 'starting'), num: true },
  { label: 'Waiting for a machine', value: (m) => w(m, 'idle'), num: true },
  { label: 'Busy slots', value: (m) => m.running, text: (m) => `${m.running} of ${m.slots}`, num: true },
  { label: 'Waiting, interactive', value: (m) => m.queued.interactive, num: true },
  { label: 'Waiting, batch', value: (m) => m.queued.batch, num: true },
  { label: 'Demand (GPUs)', value: (m) => m.demand_gpus.interactive + m.demand_gpus.batch, text: (m) => sig(m.demand_gpus.interactive + m.demand_gpus.batch), num: true },
  { label: 'Capacity (GPUs)', value: (m) => m.capacity_gpus, text: (m) => sig(m.capacity_gpus), num: true },
  { label: 'Requests per minute, last 5 min', value: (m) => m.recent_requests_per_minute, text: (m) => num(m.recent_requests_per_minute, 1), num: true },
  { label: 'Requests', value: (m) => m.requests, text: (m) => compact(m.requests), num: true },
  { label: 'Failed', value: (m) => m.failed, text: (m) => compact(m.failed), num: true },
  { label: 'First token p50', value: (m) => p(m.time_to_first_token, 'p50'), text: (m) => secs(m.time_to_first_token.p50), num: true },
  { label: 'First token p90', value: (m) => p(m.time_to_first_token, 'p90'), text: (m) => secs(m.time_to_first_token.p90), num: true },
  { label: 'Queue wait p50', value: (m) => p(m.queue_wait, 'p50'), text: (m) => secs(m.queue_wait.p50), num: true },
  { label: 'Queue wait p90', value: (m) => p(m.queue_wait, 'p90'), text: (m) => secs(m.queue_wait.p90), num: true },
  { label: 'Startup p50', value: (m) => p(m.startup, 'p50'), text: (m) => secs(m.startup.p50), num: true },
  { label: 'Startups', value: (m) => m.startup.count, num: true },
];

const dw = (d: Deployment, k: string) => d.workers[k] ?? 0;

const deploymentColumns: Column<Deployment>[] = [
  { label: 'Model', value: (d) => d.model },
  { label: 'Deployment', value: (d) => d.name },
  { label: 'Hardware', value: (d) => d.hardware || null, wrap: true },
  { label: 'In service', value: (d) => dw(d, 'in_service'), num: true },
  { label: 'Starting', value: (d) => dw(d, 'starting'), num: true },
  { label: 'Waiting for a machine', value: (d) => dw(d, 'idle'), num: true },
  { label: 'Being removed', value: (d) => dw(d, 'removing'), num: true },
  { label: 'Most workers', value: (d) => (d.fixed ? null : d.max_workers), num: true },
  { label: 'Slots each', value: (d) => d.slots, num: true },
  { label: 'Allowed', value: (d) => allowed(d), wrap: true },
  {
    label: 'Usual startup', value: (d) => (d.fixed ? null : d.usual_startup_seconds), num: true,
    text: (d) => (d.fixed ? 'Fixed address' : secs(d.usual_startup_seconds) + (d.startup_measured ? '' : ' (not measured yet)')),
  },
];

interface SeriesRow { t: number; r: number | null; f: number | null; q: number | null }
const seriesColumns: Column<SeriesRow>[] = [
  { label: 'Time', value: (r) => r.t, text: (r) => when(r.t) },
  { label: 'Requests per minute', value: (r) => r.r, text: (r) => num(r.r, 1), num: true },
  { label: 'First token, median', value: (r) => r.f, text: (r) => secs(r.f), num: true },
  { label: 'Requests waiting', value: (r) => r.q, num: true },
];

function ModelCard({ m, d }: { m: Model; d: Stats }) {
  const from = new Date(d.window_start).getTime(), to = new Date(d.generated_at).getTime();
  const s = m.series;
  const pts = (arr: (number | null)[]) => s.t.map((t, i) => ({ t, v: arr[i] ?? null }));
  const gap = 2.5 * s.step_seconds * 1000;
  const rows = useMemo(
    () => s.t.map((t, i) => ({ t, r: s.requests_per_minute[i], f: s.ttft_p50_seconds[i], q: s.queued[i] })),
    [s],
  );
  const [q, setQ] = useState('');
  return (
    <div className="card">
      <div className="card-head">
        <h3>{m.name}</h3>
        <span className="muted">{m.description || ''}</span>
      </div>
      <div className="charts">
        <LineChart title="Requests per minute" points={pts(s.requests_per_minute)} from={from} to={to} gap={gap}
          fmt={(v) => num(v, 1)} label={`${m.name}: requests per minute over time`} />
        <LineChart title="First token, median" points={pts(s.ttft_p50_seconds)} from={from} to={to} gap={gap}
          fmt={secs} label={`${m.name}: median time to first token over time`} />
        <LineChart title="Requests waiting" points={pts(s.queued)} from={from} to={to} gap={gap}
          fmt={(v) => num(v, 0)} label={`${m.name}: requests waiting over time`} />
      </div>
      <HowToReadChart />
      <details className="numbers">
        <summary>Show the numbers</summary>
        <div className="filters">
          <input type="search" placeholder="Filter times" aria-label={`Filter ${m.name} numbers`} value={q}
            onChange={(e) => setQ(e.target.value)} />
        </div>
        <Table rows={rows} columns={seriesColumns} rowKey={(r) => String(r.t)} search={q} desc showCount
          empty="No samples yet." label={`${m.name} over time`} />
      </details>
    </div>
  );
}

export function ModelsTab({ d, charts }: { d?: Stats; charts: boolean }) {
  const [mq, setMq] = useState('');
  const [dq, setDq] = useState('');
  return (
    <>
      <h2>Models</h2>
      <p className="note">{d ? sinceNote(d.models.length ? d.models[0].since : d.window_start, d, 'Requests and times') : ''}</p>
      <div className="filters">
        <input type="search" placeholder="Filter models" aria-label="Filter models" value={mq} onChange={(e) => setMq(e.target.value)} />
      </div>
      <Table rows={d?.models ?? []} columns={modelColumns} rowKey={(m) => m.name} search={mq} showCount
        empty={d ? 'No models are configured.' : 'Loading…'} label="Models" />
      <details className="how">
        <summary>How to read</summary>
        <ul>
          <li>Demand and capacity are in GPUs of the model&apos;s reference hardware: the work arriving, and what the workers in service can do.</li>
          <li>First token: time from a worker taking a streamed request to its first output.</li>
          <li>Queue wait: time from a request&apos;s arrival to a worker taking it.</li>
          <li>Startup: time from a worker&apos;s job starting to the worker being ready.</li>
          <li>Times are estimates within ranges; p50 is the median, p90 the time 90% of requests beat.</li>
        </ul>
      </details>
      <h2>Deployments</h2>
      <div className="filters">
        <input type="search" placeholder="Filter deployments" aria-label="Filter deployments" value={dq} onChange={(e) => setDq(e.target.value)} />
      </div>
      <Table rows={d?.deployments ?? []} columns={deploymentColumns} rowKey={(x) => x.model + '/' + x.name} search={dq} showCount
        label="Deployments" />
      <h2>Over time</h2>
      <div className="cards">
        {charts && d?.models.map((m) => <ModelCard key={m.name} m={m} d={d} />)}
      </div>
    </>
  );
}

const workerColumns: Column<Worker>[] = [
  { label: 'Worker', value: (x) => x.id },
  { label: 'Job', value: (x) => x.job || null },
  { label: 'Model', value: (x) => x.model },
  { label: 'Deployment', value: (x) => x.deployment },
  { label: 'Machine', value: (x) => x.machine || null },
  { label: 'Hardware', value: (x) => x.hardware || null, wrap: true },
  { label: 'Status', value: (x) => x.status, cell: (x) => <Status text={x.status} /> },
  { label: 'In service since', value: (x) => x.in_service_since || null, text: (x) => when(x.in_service_since) },
  { label: 'Slots', value: (x) => x.slots, num: true },
  { label: 'Running', value: (x) => x.running, num: true },
  { label: 'Prompt speed (tokens/s)', value: (x) => x.prefill_tps, text: (x) => num(x.prefill_tps, 0), num: true },
  { label: 'Output, one request (tokens/s)', value: (x) => x.decode_tps, text: (x) => num(x.decode_tps, 1), num: true },
  { label: 'Output, all slots (tokens/s)', value: (x) => x.decode_total_tps, text: (x) => num(x.decode_total_tps, 0), num: true },
  { label: 'Speed vs expected', value: (x) => x.speed_ratio, text: (x) => pct(x.speed_ratio), num: true },
];

export function WorkersTab({ d }: { d?: Stats }) {
  const [q, setQ] = useState('');
  const [model, setModel] = useState('');
  const [status, setStatus] = useState('');
  const statuses = useMemo(() => [...new Set((d?.workers ?? []).map((x) => x.status))].sort(), [d]);
  const filter = useMemo(
    () => (x: Worker) => (!model || x.model === model) && (!status || x.status === status),
    [model, status],
  );
  return (
    <>
      <h2>Workers</h2>
      <div className="filters">
        <input type="search" placeholder="Filter workers" aria-label="Filter workers" value={q} onChange={(e) => setQ(e.target.value)} />
        <label>Model
          <select value={model} onChange={(e) => setModel(e.target.value)}>
            <option value="">All models</option>
            {d?.models.map((m) => <option key={m.name} value={m.name}>{m.name}</option>)}
          </select>
        </label>
        <label>Status
          <select value={status} onChange={(e) => setStatus(e.target.value)}>
            <option value="">All</option>
            {statuses.map((s) => <option key={s} value={s}>{s}</option>)}
          </select>
        </label>
      </div>
      <Table rows={d?.workers ?? []} columns={workerColumns} rowKey={(x) => x.id} search={q} filter={filter} sort={2}
        showCount empty="No workers." label="Workers"
        onClearFilters={() => { setQ(''); setModel(''); setStatus(''); }} />
      <details className="how">
        <summary>How to read</summary>
        <ul>
          <li>Prompt speed: prompt tokens read per second, measured when the worker started.</li>
          <li>Output speed: tokens written per second by one request alone, and by all requests together with every slot busy.</li>
          <li>Speed vs expected: the worker&apos;s speed on real requests compared with the usual speed of its hardware. 100% is as expected.</li>
        </ul>
      </details>
    </>
  );
}

const usageColumns: Column<UsageRow>[] = [
  { label: 'User', value: (u) => u.user },
  { label: 'Model', value: (u) => u.model },
  { label: 'GPU time', value: (u) => u.gpu_seconds, text: (u) => secs(u.gpu_seconds), num: true },
  { label: 'Share of the model', value: (u) => u.share, text: (u) => pct(u.share), cell: (u) => <Meter share={u.share} /> },
  { label: 'Prompt tokens', value: (u) => u.prompt_tokens, text: (u) => compact(u.prompt_tokens), num: true },
  { label: 'Cached prompt tokens', value: (u) => u.cached_tokens, text: (u) => compact(u.cached_tokens), num: true },
  { label: 'Output tokens', value: (u) => u.output_tokens, text: (u) => compact(u.output_tokens), num: true },
  { label: 'Weight', value: (u) => u.weight, num: true },
  { label: 'Recent use (GPUs)', value: (u) => u.recent_gpus, text: (u) => sig(u.recent_gpus), num: true },
  {
    label: 'Received vs fair share', num: true,
    value: (u) => (u.fair_gpu_seconds > 0 ? u.received_gpu_seconds / u.fair_gpu_seconds : null),
    text: (u) => (u.fair_gpu_seconds > 0 ? pct(u.received_gpu_seconds / u.fair_gpu_seconds) : '—'),
  },
  { label: 'Running', value: (u) => u.running, num: true },
  { label: 'Waiting', value: (u) => u.queued, num: true },
];

export function UsageTab({ d }: { d?: Stats }) {
  const [q, setQ] = useState('');
  const [model, setModel] = useState('');
  const filter = useMemo(() => (u: UsageRow) => !model || u.model === model, [model]);
  return (
    <>
      <h2>Usage</h2>
      <p className="note">{d ? sinceNote(d.usage.since, d, 'GPU time') : ''}</p>
      <div className="filters">
        <input type="search" placeholder="Filter users" aria-label="Filter users" value={q} onChange={(e) => setQ(e.target.value)} />
        <label>Model
          <select value={model} onChange={(e) => setModel(e.target.value)}>
            <option value="">All models</option>
            {d?.models.map((m) => <option key={m.name} value={m.name}>{m.name}</option>)}
          </select>
        </label>
      </div>
      <Table rows={d?.usage.rows ?? []} columns={usageColumns} rowKey={(u) => u.user + '\u0000' + u.model} search={q}
        filter={filter} sort={2} desc showCount empty="Nobody has used a model in this time range." label="Usage"
        onClearFilters={() => { setQ(''); setModel(''); }} />
      <details className="how">
        <summary>How to read</summary>
        <ul>
          <li>GPU time is time on the model&apos;s reference GPU. A request costs the same on any GPU.</li>
          <li><span className="meter"><span className="track"><span className="fill fill-sample" /></span></span>Share: the user&apos;s part of the model&apos;s GPU time in the time range.</li>
          <li>Tokens are in the time range. Prompt tokens include the cached ones, which the worker already held and which cost no GPU time.</li>
          <li>
            {d
              ? `Recent use: average GPUs in use, with use ${secs(d.half_life_seconds)} ago counting half as much as use now. Users with less recent use for their weight go first.`
              : 'Recent use: average GPUs in use, counting older use less. Users with less recent use for their weight go first.'}
          </li>
          <li>Received vs fair share: GPU time received since the router started, compared with an equal split by weight among the users with requests at each moment. 100% is a fair share.</li>
        </ul>
      </details>
    </>
  );
}
