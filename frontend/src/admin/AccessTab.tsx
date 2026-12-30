'use client';

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useCallback, useMemo, useState } from 'react';
import { Column, Table } from '@/components/Table';
import { createToken, listLeases, listTokens, revokeToken, Unavailable } from '@/lib/api';
import { when } from '@/lib/format';
import type { Spec } from '@/lib/tokenSpec';
import type { Lease, Token, TokenState } from '@/lib/types';
import { SecretBox } from './SecretBox';
import { TokenForm } from './TokenForm';

const STATES: [TokenState | '', string][] = [
  ['', 'All'],
  ['active', 'Active'],
  ['expired', 'Expired'],
  ['revoked', 'Revoked'],
];

const scope = (l: string[]) => (l.includes('*') ? 'Every model' : l.join(' ') || null);

// withToken puts a token into the list, in place of any copy of it.
export function withToken(list: Token[] | undefined, t: Token): Token[] {
  const rest = (list ?? []).filter((x) => x.id !== t.id);
  return [t, ...rest];
}

const leaseColumns: Column<Lease>[] = [
  { label: 'Model', value: (l) => l.model },
  { label: 'User', value: (l) => l.user },
  { label: 'Gateway', value: (l) => l.gateway || null },
  { label: 'Token', value: (l) => l.token || null },
  { label: 'Since', value: (l) => l.since, text: (l) => when(l.since) },
  { label: 'Ends', value: (l) => l.until, text: (l) => when(l.until) },
];

// AccessTab reads tokens and leases while active, again each time it becomes
// active.
export function AccessTab({ models, active = true }: { models: string[]; active?: boolean }) {
  const qc = useQueryClient();
  const tokens = useQuery({ queryKey: ['tokens'], queryFn: listTokens, enabled: active });
  const leases = useQuery({ queryKey: ['leases'], queryFn: listLeases, enabled: active });
  const [secret, setSecret] = useState<string | null>(null);
  const [search, setSearch] = useState('');
  const [state, setState] = useState<TokenState | ''>('active');
  const [actionError, setActionError] = useState('');

  const create = useMutation({
    mutationFn: createToken,
    onSuccess: (d) => {
      // Show the new token at once, whatever the refresh brings, and make
      // sure the filters do not hide it.
      qc.setQueryData<Token[]>(['tokens'], (old) => withToken(old, d.token));
      setState((s) => (s === '' || s === d.token.state ? s : d.token.state));
      setSearch('');
      setSecret(d.secret);
      void qc.invalidateQueries({ queryKey: ['tokens'] });
    },
  });

  const revoke = useMutation({
    mutationFn: revokeToken,
    onSuccess: (t) => {
      qc.setQueryData<Token[]>(['tokens'], (old) => (old ?? []).map((x) => (x.id === t.id ? t : x)));
      void qc.invalidateQueries({ queryKey: ['tokens'] });
      void qc.invalidateQueries({ queryKey: ['leases'] });
      setActionError('');
    },
    onError: (e) => setActionError('Cannot revoke: ' + e.message),
  });

  const onCreate = useCallback(async (spec: Spec) => { await create.mutateAsync(spec); }, [create]);

  const columns = useMemo<Column<Token>[]>(() => [
    { label: 'Token', value: (t) => t.id },
    { label: 'Kind', value: (t) => (t.kind === 'user' ? 'User' : 'Gateway') },
    { label: 'User or gateway', value: (t) => t.user || t.gateway },
    { label: 'Models', value: (t) => scope(t.models), wrap: true },
    { label: 'May warm', value: (t) => scope(t.warm), text: (t) => scope(t.warm) ?? 'None', wrap: true },
    { label: 'Note', value: (t) => t.note || null, wrap: true },
    { label: 'State', value: (t) => t.state, text: (t) => t.state[0].toUpperCase() + t.state.slice(1) },
    { label: 'Created', value: (t) => t.created_at, text: (t) => when(t.created_at) },
    { label: 'Created by', value: (t) => t.created_by || null },
    { label: 'Expires', value: (t) => t.expires_at || null, text: (t) => (t.expires_at ? when(t.expires_at) : 'Never') },
    { label: 'Last used', value: (t) => t.last_used || null, text: (t) => when(t.last_used) },
    { label: 'Revoked by', value: (t) => t.revoked_by || null },
    {
      label: '', value: () => null, text: () => '',
      cell: (t) => t.state !== 'active' ? null : (
        <button
          type="button"
          className="action"
          onClick={() => {
            const who = t.user || t.gateway;
            if (!confirm(`Revoke token ${t.id} (${who})? Requests with it will fail at once.`)) return;
            revoke.mutate(t.id);
          }}
        >
          Revoke
        </button>
      ),
    },
  ], [revoke]);

  const rows = useMemo(() => tokens.data ?? [], [tokens.data]);
  const counts = useMemo(() => {
    const c: Record<string, number> = { '': rows.length };
    for (const t of rows) c[t.state] = (c[t.state] ?? 0) + 1;
    return c;
  }, [rows]);
  const filter = useMemo(() => (t: Token) => !state || t.state === state, [state]);

  const unavailable = [tokens.error, leases.error].find((e) => e instanceof Unavailable);
  const loadError = !unavailable && (tokens.error || leases.error);

  return (
    <>
      <h2>API tokens</h2>
      <p className="note">A user token is one user&apos;s. A gateway token is for a front end such as LiteLLM, which names the user with each request.</p>
      {unavailable ? (
        <div className="unavailable" role="status">{unavailable.message}</div>
      ) : (
        <>
          <TokenForm models={models} onCreate={onCreate} />
          {secret && <SecretBox secret={secret} onClose={() => setSecret(null)} />}
          <span className="error" role="alert">
            {loadError ? 'Cannot load: ' + loadError.message : actionError}
          </span>
          <div className="filters">
            <input type="search" placeholder="Filter tokens" aria-label="Filter tokens" autoComplete="off"
              value={search} onChange={(e) => setSearch(e.target.value)} />
            <label>State
              <select value={state} onChange={(e) => setState(e.target.value as TokenState | '')}>
                {STATES.map(([v, label]) => <option key={v} value={v}>{`${label} (${counts[v] ?? 0})`}</option>)}
              </select>
            </label>
          </div>
          <Table rows={rows} columns={columns} rowKey={(t) => t.id} search={search} filter={filter} sort={7} desc showCount
            empty={tokens.isPending ? 'Loading…' : 'No tokens.'} label="API tokens"
            onClearFilters={() => { setSearch(''); setState(''); }} />
          <h2>Warm leases</h2>
          <p className="note">Callers keeping a model running. Each lease keeps at least one worker until it ends.</p>
          <LeaseTable leases={leases.data ?? []} />
        </>
      )}
    </>
  );
}

function LeaseTable({ leases }: { leases: Lease[] }) {
  const [q, setQ] = useState('');
  return (
    <>
      <div className="filters">
        <input type="search" placeholder="Filter leases" aria-label="Filter leases" autoComplete="off"
          value={q} onChange={(e) => setQ(e.target.value)} />
      </div>
      <Table rows={leases} columns={leaseColumns} rowKey={(l) => [l.model, l.user, l.gateway, l.token].join('\u0000')} search={q}
        showCount empty="No warm leases." label="Warm leases" />
    </>
  );
}
