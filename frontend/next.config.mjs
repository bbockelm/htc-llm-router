/** @type {import('next').NextConfig} */

// Two pages, each built on its own: the admin page under /ui/ and the public
// status page under /public/, where nothing of the admin page may be served.
// UI_PAGE picks one; scripts/build.mjs builds both.
const page = process.env.UI_PAGE === 'public' ? 'public' : 'admin';
const basePath = page === 'public' ? '/public' : '/ui';

// Where `next dev` sends data requests: the router's admin listener.
const backend = process.env.ROUTER_ADMIN_URL || 'http://127.0.0.1:9090';

const production = process.env.NODE_ENV === 'production';

const nextConfig = {
  // In production, a static export to embed in the Go binary.
  ...(production ? { output: 'export' } : {}),
  basePath,
  trailingSlash: true,
  // Only this page's files are routes: page.admin.tsx or page.public.tsx.
  // In `next dev`, src/proxy.dev.ts adds ROUTER_ADMIN_KEY to data requests.
  pageExtensions: production ? [`${page}.tsx`] : [`${page}.tsx`, 'dev.ts'],
  poweredByHeader: false,
  reactStrictMode: true,

  // In `next dev`, data comes from a router.
  ...(production ? {} : {
    // The router's paths have no trailing slash.
    skipTrailingSlashRedirect: true,
    async rewrites() {
      return [
        { source: '/api/:path*', destination: `${backend}${basePath}/api/:path*` },
        { source: '/admin/:path*', destination: `${backend}/admin/:path*`, basePath: false },
      ];
    },
  }),
};

export default nextConfig;
