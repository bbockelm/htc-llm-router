// Formatting shared by the pages. A missing or non-finite value is a dash.

type Num = number | null | undefined;

function missing(v: Num): v is null | undefined {
  return v === null || v === undefined || !Number.isFinite(v);
}

export function num(v: Num, digits = 1): string {
  if (missing(v)) return '—';
  return v.toLocaleString(undefined, { maximumFractionDigits: digits });
}

// sig keeps two significant digits of small numbers, down to 0.001.
export function sig(v: Num): string {
  if (missing(v)) return '—';
  if (v === 0 || Math.abs(v) >= 1) return num(v, 2);
  if (Math.abs(v) < 0.001) return (v < 0 ? '> −' : '< ') + num(0.001, 3);
  return v.toLocaleString(undefined, { maximumSignificantDigits: 2 });
}

export function compact(v: Num): string {
  if (missing(v)) return '—';
  return v.toLocaleString(undefined, { notation: 'compact', maximumFractionDigits: 1 });
}

export function secs(v: Num): string {
  if (missing(v)) return '—';
  if (v < 1) return num(v, 2) + ' s';
  if (v < 60) return num(v, 1) + ' s';
  if (v < 3600) return num(v / 60, 1) + ' min';
  return num(v / 3600, 1) + ' h';
}

export function pct(v: Num): string {
  if (missing(v)) return '—';
  return num(v * 100, 0) + '%';
}

export function when(iso: string | number | null | undefined): string {
  if (iso === null || iso === undefined || iso === '') return '—';
  const d = new Date(iso);
  const now = new Date();
  const time = d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  if (d.toDateString() === now.toDateString()) return time;
  return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) + ' ' + time;
}
