// For `next dev` only: whether a request passed through to the router's admin
// listener gets ROUTER_ADMIN_KEY, and the Authorization header to send.

// The dev server's paths that are passed through to the router's admin routes:
// the admin page's data and the token API. The public page's data is not.
const adminPaths = ['/ui/api/', '/admin/'];

const localHosts = new Set(['localhost', '127.0.0.1', '[::1]']);

// hostName is the host in a Host header, without its port.
export function hostName(host: string): string {
  const h = host.trim().toLowerCase();
  if (h.startsWith('[')) {
    const end = h.indexOf(']');
    return end < 0 ? h : h.slice(0, end + 1);
  }
  const colon = h.indexOf(':');
  return colon < 0 ? h : h.slice(0, colon);
}

// adminAuthorization is the Authorization header for a request to path (with
// the base path) whose Host header is host, or undefined to send none.
export function adminAuthorization(path: string, host: string | null, key: string | undefined): string | undefined {
  if (!key || host === null || !localHosts.has(hostName(host))) return undefined;
  if (!adminPaths.some((p) => path.startsWith(p))) return undefined;
  return `Bearer ${key}`;
}
