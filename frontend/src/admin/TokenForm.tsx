'use client';

import { useState, type FormEvent } from 'react';
import { MultiSelect } from '@/components/MultiSelect';
import { emptyForm, toSpec, warmChoices, type Spec, type TokenForm as Form } from '@/lib/tokenSpec';

const EXPIRY = [
  ['', 'Never'],
  ['1', '1 day'],
  ['7', '7 days'],
  ['30', '30 days'],
  ['90', '90 days'],
  ['365', '1 year'],
] as const;

interface Props {
  models: string[];
  // onCreate makes the token; it throws to report a failure.
  onCreate: (spec: Spec) => Promise<void>;
}

// TokenForm asks for what a new token may do.
export function TokenForm({ models, onCreate }: Props) {
  const [f, setF] = useState<Form>(emptyForm);
  const [expiry, setExpiry] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const set = (p: Partial<Form>) => setF((old) => ({ ...old, ...p }));

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const spec = toSpec(f, models);
    if ('error' in spec) {
      setError(spec.error);
      return;
    }
    setBusy(true);
    try {
      await onCreate(spec);
      setError('');
      set({ name: '', note: '' });
    } catch (err) {
      setError('Cannot create: ' + (err instanceof Error ? err.message : String(err)));
    } finally {
      setBusy(false);
    }
  };

  const warmable = warmChoices(f, models);
  // Other needs a number of days; blank is not never.
  const days = Number(f.expiresDays);
  const daysBad = expiry === 'other' && (f.expiresDays.trim() === '' || !Number.isFinite(days) || days <= 0);
  return (
    <form className="token-form" onSubmit={submit} aria-label="New token">
      <label>Kind
        <select value={f.kind} onChange={(e) => set({ kind: e.target.value as Form['kind'] })}>
          <option value="user">User</option>
          <option value="gateway">Gateway</option>
        </select>
      </label>
      <label>{f.kind === 'user' ? 'User' : 'Gateway name'}
        <input
          type="text"
          value={f.name}
          onChange={(e) => set({ name: e.target.value })}
          required
          maxLength={f.kind === 'user' ? 256 : 64}
          autoComplete="off"
          placeholder={f.kind === 'user' ? 'alice@example.edu' : 'litellm'}
        />
      </label>
      <div className="field">
        <span>Models</span>
        <div className="pair">
          <select aria-label="Models" value={f.modelScope} onChange={(e) => set({ modelScope: e.target.value as Form['modelScope'] })}>
            <option value="every">Every model</option>
            <option value="chosen">Chosen models</option>
          </select>
          {f.modelScope === 'chosen' && (
            <MultiSelect label="Models it may use" options={models} value={f.models} onChange={(v) => set({ models: v })}
              placeholder="Choose models" />
          )}
        </div>
      </div>
      <div className="field">
        <span>May warm</span>
        <div className="pair">
          <select aria-label="May warm" value={f.warmScope} onChange={(e) => set({ warmScope: e.target.value as Form['warmScope'] })}>
            <option value="none">None</option>
            <option value="every">{f.modelScope === 'every' ? 'Every model' : 'Every chosen model'}</option>
            <option value="chosen">Chosen models</option>
          </select>
          {f.warmScope === 'chosen' && (
            <MultiSelect label="Models it may keep warm" options={warmable} value={f.warm} onChange={(v) => set({ warm: v })}
              placeholder="Choose models" />
          )}
        </div>
      </div>
      <div className="field">
        <span>Expires</span>
        <div className="pair">
          <select
            aria-label="Expires"
            value={expiry}
            onChange={(e) => {
              setExpiry(e.target.value);
              set({ expiresDays: e.target.value === 'other' ? '' : e.target.value });
            }}
          >
            {EXPIRY.map(([v, label]) => <option key={v} value={v}>{label}</option>)}
            <option value="other">Other</option>
          </select>
          {expiry === 'other' && (
            <label className="pair">
              <input type="number" min="0" step="any" aria-label="Days" value={f.expiresDays} required
                aria-invalid={daysBad} onChange={(e) => set({ expiresDays: e.target.value })} />
              days
            </label>
          )}
        </div>
      </div>
      <label>Note
        <input type="text" value={f.note} onChange={(e) => set({ note: e.target.value })} maxLength={256} autoComplete="off" />
      </label>
      <button type="submit" disabled={busy || daysBad}>Create token</button>
      {daysBad && <span className="error">Enter a number of days above zero.</span>}
      {error && <span className="error" role="alert">{error}</span>}
    </form>
  );
}
