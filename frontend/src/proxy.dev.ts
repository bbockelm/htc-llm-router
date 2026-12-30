// In `next dev` only: sends ROUTER_ADMIN_KEY, when set, as the bearer
// credential on requests passed through to the router's admin listener.
import { NextResponse, type NextRequest } from 'next/server';

export function proxy(request: NextRequest) {
  const key = process.env.ROUTER_ADMIN_KEY;
  if (!key) return NextResponse.next();
  const headers = new Headers(request.headers);
  headers.set('Authorization', `Bearer ${key}`);
  return NextResponse.next({ request: { headers } });
}
