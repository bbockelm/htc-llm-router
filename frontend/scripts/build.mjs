// Builds both pages as static exports: dist/ui and dist/public.
import { spawnSync } from 'node:child_process';
import { rmSync, renameSync, mkdirSync } from 'node:fs';

rmSync('dist', { recursive: true, force: true });
mkdirSync('dist');
for (const [page, dir] of [['admin', 'ui'], ['public', 'public']]) {
  rmSync('out', { recursive: true, force: true });
  const r = spawnSync('next', ['build'], {
    stdio: 'inherit',
    shell: process.platform === 'win32',
    env: { ...process.env, NODE_ENV: 'production', UI_PAGE: page },
  });
  if (r.status !== 0) process.exit(r.status ?? 1);
  renameSync('out', `dist/${dir}`);
}
