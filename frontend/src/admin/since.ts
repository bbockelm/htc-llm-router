import { when } from '@/lib/format';
import type { Stats } from '@/lib/types';

// sinceNote says where a tab's figures start.
export function sinceNote(iso: string, d: Stats, what: string): string {
  const from = new Date(iso).getTime(), start = new Date(d.window_start).getTime();
  if (from > start + 60000) return `${what} since ${when(iso)}, the earliest data the router has.`;
  return `${what} from ${when(d.window_start)} to now.`;
}
