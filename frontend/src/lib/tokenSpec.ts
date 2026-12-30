// What the token form holds, and the request it makes. The router reads a
// missing models as every model and a missing warm as none; an empty models
// is refused, so it is never sent.

export type Kind = 'user' | 'gateway';
export type ModelScope = 'every' | 'chosen';
export type WarmScope = 'none' | 'every' | 'chosen';

export interface TokenForm {
  kind: Kind;
  name: string;
  modelScope: ModelScope;
  models: string[];
  warmScope: WarmScope;
  warm: string[];
  // Days until the token ends; '' is never.
  expiresDays: string;
  note: string;
}

export const emptyForm: TokenForm = {
  kind: 'user',
  name: '',
  modelScope: 'every',
  models: [],
  warmScope: 'none',
  warm: [],
  expiresDays: '',
  note: '',
};

export interface Spec {
  kind: Kind;
  user?: string;
  gateway?: string;
  models?: string[];
  warm?: string[];
  expires_in?: number;
  note?: string;
}

const gatewayRE = /^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$/;

// warmChoices are the models the form may offer to warm.
export function warmChoices(f: TokenForm, all: string[]): string[] {
  return f.modelScope === 'every' ? all : all.filter((m) => f.models.includes(m));
}

// toSpec turns the form into a request, or returns what is wrong with it.
export function toSpec(f: TokenForm, all: string[]): Spec | { error: string } {
  const name = f.name.trim();
  if (!name) return { error: f.kind === 'user' ? 'Enter a user.' : 'Enter a gateway name.' };
  if (f.kind === 'gateway' && !gatewayRE.test(name)) {
    return { error: 'A gateway name is letters, digits and . _ @ -, at most 64 characters.' };
  }
  const spec: Spec = { kind: f.kind };
  if (f.kind === 'user') spec.user = name;
  else spec.gateway = name;

  if (f.modelScope === 'chosen') {
    const models = all.filter((m) => f.models.includes(m));
    if (models.length === 0) return { error: 'Choose at least one model.' };
    spec.models = models;
  }

  if (f.warmScope === 'every') {
    // Every model it may use: all of them, now and later, or the chosen ones.
    spec.warm = spec.models ? [...spec.models] : ['*'];
  } else if (f.warmScope === 'chosen') {
    const warm = warmChoices(f, all).filter((m) => f.warm.includes(m));
    if (warm.length === 0) return { error: 'Choose at least one model to keep warm.' };
    spec.warm = warm;
  }

  const days = f.expiresDays.trim();
  if (days !== '') {
    const d = Number(days);
    if (!Number.isFinite(d) || d <= 0) return { error: 'Days must be a number above zero, or blank for never.' };
    if (d > 36500) return { error: 'A token lasts at most 100 years.' };
    spec.expires_in = Math.max(1, Math.round(d * 86400));
  }

  const note = f.note.trim();
  if (note) spec.note = note;
  return spec;
}
