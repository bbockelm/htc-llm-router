// In `next dev` only: sends ROUTER_ADMIN_KEY, when set, as the bearer
// credential on requests passed through to the router's admin routes, when the
// dev server was reached by a local host name. The public page's requests never
// get it.
import { NextResponse, type NextRequest } from 'next/server';
import { adminAuthorization } from '@/lib/devAdminKey';

export function proxy(request: NextRequest) {
  const path = request.nextUrl.basePath + request.nextUrl.pathname;
  const auth = adminAuthorization(path, request.headers.get('host'), process.env.ROUTER_ADMIN_KEY);
  if (!auth) return NextResponse.next();
  const headers = new Headers(request.headers);
  headers.set('Authorization', auth);
  return NextResponse.next({ request: { headers } });
}
