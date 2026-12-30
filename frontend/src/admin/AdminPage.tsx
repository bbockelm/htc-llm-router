'use client';

import { useQuery } from '@tanstack/react-query';
import { useMemo } from 'react';
import { getStats } from '@/lib/api';
import { num, secs } from '@/lib/format';
import type { Stats } from '@/lib/types';
import { useHash, useStored } from '@/lib/useBrowserState';
import { AccessTab } from './AccessTab';
import { ModelsTab, UsageTab, WorkersTab } from './StatsTabs';

const REFRESH_MS = 30000;
const TABS = [
  ['models', 'Models'],
  ['workers', 'Workers'],
  ['usage', 'Usage'],
  ['access', 'Access'],
] as const;
type Tab = (typeof TABS)[number][0];
const WINDOWS = [
  ['hour', 'Last hour'],
  ['day', 'Last day'],
  ['week', 'Last week'],
] as const;

function Tiles({ d }: { d: Stats }) {
  let inService = 0, queued = 0, rate = 0, gpu = 0;
  for (const m of d.models) {
    inService += m.workers.in_service ?? 0;
    queued += m.queued.interactive + m.queued.batch;
    rate += m.recent_requests_per_minute;
  }
  for (const u of d.usage.rows) gpu += u.gpu_seconds;
  const tiles: [string, string][] = [
    ['Workers in service', num(inService, 0)],
    ['Requests waiting', num(queued, 0)],
    ['Requests per minute, last 5 minutes', num(rate, 1)],
    ['GPU time in the time range', secs(gpu)],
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

export function AdminPage() {
  // The tab is in the address; the time range is remembered.
  const [hash, select] = useHash();
  const tab: Tab = TABS.find(([t]) => t === hash)?.[0] ?? 'models';
  const [stored, changeWindow] = useStored('window');
  const win = WINDOWS.find(([w]) => w === stored)?.[0] ?? 'hour';

  const q = useQuery({ queryKey: ['stats', win], queryFn: () => getStats(win), refetchInterval: REFRESH_MS });
  const d = q.data;
  const modelNames = useMemo(() => (d ? d.models.map((m) => m.name) : []), [d]);

  return (
    <>
      <header>
        <h1>LLM router</h1>
        <div className="filters">
          <label>
            Time range
            <select value={win} onChange={(e) => changeWindow(e.target.value)}>
              {WINDOWS.map(([w, label]) => <option key={w} value={w}>{label}</option>)}
            </select>
          </label>
          {d && <span className="muted">Updated {new Date(d.generated_at).toLocaleTimeString()}</span>}
          <span className="error" role="alert">{q.error ? 'Cannot load: ' + q.error.message : ''}</span>
        </div>
        {d && <Tiles d={d} />}
        <nav role="tablist">
          {TABS.map(([t, label]) => (
            <button
              key={t}
              role="tab"
              id={'tab-' + t}
              aria-controls={t}
              aria-selected={tab === t}
              onClick={() => select(t)}
            >
              {label}
            </button>
          ))}
        </nav>
      </header>
      <main className={q.isFetching && !d ? 'loading' : undefined}>
        <section className="panel" id="models" role="tabpanel" aria-labelledby="tab-models" hidden={tab !== 'models'}>
          <ModelsTab d={d} charts={tab === 'models'} />
        </section>
        <section className="panel" id="workers" role="tabpanel" aria-labelledby="tab-workers" hidden={tab !== 'workers'}>
          <WorkersTab d={d} />
        </section>
        <section className="panel" id="usage" role="tabpanel" aria-labelledby="tab-usage" hidden={tab !== 'usage'}>
          <UsageTab d={d} />
        </section>
        <section className="panel" id="access" role="tabpanel" aria-labelledby="tab-access" hidden={tab !== 'access'}>
          {/* Kept while hidden, so that a new token's secret outlasts a look at another tab. */}
          <AccessTab models={modelNames} active={tab === 'access'} />
        </section>
      </main>
    </>
  );
}
