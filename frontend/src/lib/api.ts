import type { Lease, PublicStatus, Stats, Token } from './types';

// The admin page's data, under its own prefix.
export async function getStats(window: string): Promise<Stats> {
  const r = await fetch('/ui/api/stats?window=' + encodeURIComponent(window), { cache: 'no-store' });
  if (!r.ok) throw new Error((await r.text()).trim() || r.statusText);
  return r.json();
}

// The public page's data.
export async function getPublicStatus(): Promise<PublicStatus> {
  const r = await fetch('/public/api/status', { cache: 'no-store' });
  if (!r.ok) throw new Error(r.status === 503 ? 'the status is not available right now' : r.statusText);
  return r.json();
}

// Unavailable means tokens cannot be managed from this page: whoever runs
// the router may keep that for fewer people than the rest of the page.
export class Unavailable extends Error {}

async function admin<T>(method: string, path: string, body?: unknown): Promise<T> {
  // A proxy that wants a sign-in redirects; do not follow it.
  const init: RequestInit = { method, cache: 'no-store', headers: {}, redirect: 'manual' };
  if (body !== undefined) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify(body);
  }
  let r: Response;
  try {
    r = await fetch('/admin/' + path, init);
  } catch {
    throw new Unavailable('Token management cannot be reached from this page.');
  }
  if (r.type === 'opaqueredirect' || (r.status >= 300 && r.status < 400)) {
    throw new Unavailable('Token management needs a separate sign-in. Sign in there, then reload this page.');
  }
  if (r.status === 401 || r.status === 403) {
    throw new Unavailable('You may not manage API tokens.');
  }
  if (r.status === 404 || r.status === 502 || r.status === 503 || r.status === 504) {
    throw new Unavailable('Token management is not available here.');
  }
  if (!(r.headers.get('Content-Type') || '').startsWith('application/json')) {
    throw new Unavailable('Token management is not available here.');
  }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(d.error || r.statusText);
  return d as T;
}

export async function listTokens(): Promise<Token[]> {
  return (await admin<{ tokens: Token[] }>('GET', 'tokens')).tokens ?? [];
}

export async function listLeases(): Promise<Lease[]> {
  return (await admin<{ leases: Lease[] }>('GET', 'leases')).leases ?? [];
}

export interface Created {
  secret: string;
  token: Token;
}

export function createToken(spec: object): Promise<Created> {
  return admin<Created>('POST', 'tokens', spec);
}

export async function revokeToken(id: string): Promise<Token> {
  return (await admin<{ token: Token }>('DELETE', 'tokens/' + encodeURIComponent(id))).token;
}
