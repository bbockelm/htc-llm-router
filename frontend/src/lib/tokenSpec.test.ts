import { describe, expect, it } from 'vitest';
import { emptyForm, toSpec, warmChoices, type TokenForm } from './tokenSpec';

const all = ['big', 'fake', 'small'];
const form = (p: Partial<TokenForm>): TokenForm => ({ ...emptyForm, name: 'alice', ...p });

describe('toSpec', () => {
  it('omits models for every model and warm for none', () => {
    expect(toSpec(form({}), all)).toEqual({ kind: 'user', user: 'alice' });
  });

  it('sends the chosen models in configured order, never an empty list', () => {
    expect(toSpec(form({ modelScope: 'chosen', models: ['small', 'big'] }), all))
      .toEqual({ kind: 'user', user: 'alice', models: ['big', 'small'] });
    expect(toSpec(form({ modelScope: 'chosen', models: [] }), all)).toEqual({ error: 'Choose at least one model.' });
    // A model no longer configured is dropped, not sent.
    expect(toSpec(form({ modelScope: 'chosen', models: ['gone'] }), all)).toHaveProperty('error');
  });

  it('warms every model with the wildcard only when the token may use every model', () => {
    expect(toSpec(form({ warmScope: 'every' }), all)).toMatchObject({ warm: ['*'] });
    expect(toSpec(form({ warmScope: 'every' }), all)).not.toHaveProperty('models');
    expect(toSpec(form({ modelScope: 'chosen', models: ['fake'], warmScope: 'every' }), all))
      .toEqual({ kind: 'user', user: 'alice', models: ['fake'], warm: ['fake'] });
  });

  it('warms only chosen models the token may use', () => {
    const f = form({ modelScope: 'chosen', models: ['fake', 'small'], warmScope: 'chosen', warm: ['small', 'big'] });
    expect(warmChoices(f, all)).toEqual(['fake', 'small']);
    expect(toSpec(f, all)).toEqual({ kind: 'user', user: 'alice', models: ['fake', 'small'], warm: ['small'] });
    expect(toSpec(form({ warmScope: 'chosen', warm: [] }), all)).toHaveProperty('error');
  });

  it('names a gateway, not a user, for a gateway token', () => {
    expect(toSpec(form({ kind: 'gateway', name: ' litellm ' }), all)).toEqual({ kind: 'gateway', gateway: 'litellm' });
    expect(toSpec(form({ kind: 'gateway', name: 'has space' }), all)).toHaveProperty('error');
    expect(toSpec(form({ name: '  ' }), all)).toEqual({ error: 'Enter a user.' });
  });

  it('turns days into seconds, blank into never', () => {
    expect(toSpec(form({ expiresDays: '30' }), all)).toMatchObject({ expires_in: 30 * 86400 });
    expect(toSpec(form({ expiresDays: '0.5' }), all)).toMatchObject({ expires_in: 43200 });
    expect(toSpec(form({ expiresDays: '' }), all)).not.toHaveProperty('expires_in');
    expect(toSpec(form({ expiresDays: '0' }), all)).toHaveProperty('error');
    expect(toSpec(form({ expiresDays: 'soon' }), all)).toHaveProperty('error');
  });

  it('sends a note only when there is one', () => {
    expect(toSpec(form({ note: '  for the demo ' }), all)).toMatchObject({ note: 'for the demo' });
    expect(toSpec(form({ note: '   ' }), all)).not.toHaveProperty('note');
  });
});
