'use client';

import { useEffect, useRef, useState, type KeyboardEvent, type PointerEvent } from 'react';
import { when } from '@/lib/format';

export interface Point {
  t: number;
  v: number | null;
}

interface Props {
  title: string;
  points: Point[];
  from: number;
  to: number;
  // Points further apart than gap, in ms, are not joined.
  gap: number;
  fmt: (v: number) => string;
  label: string;
}

const H = 110, L = 40, R = 8, T = 8, B = 18;

function niceMax(v: number): number {
  if (!(v > 0)) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v)));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

// LineChart: the one chart, a value over time.
export function LineChart({ title, points, from, to, gap, fmt, label }: Props) {
  const box = useRef<HTMLDivElement>(null);
  const svgRef = useRef<SVGSVGElement>(null);
  const tipRef = useRef<HTMLDivElement>(null);
  const [W, setW] = useState(320);
  const [sel, setSel] = useState(-1);
  const [shown, setShown] = useState(false);

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const measure = () => setW(Math.max(160, el.clientWidth));
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  let last: Point | null = null;
  for (let i = points.length - 1; i >= 0; i--) if (points[i].v !== null) { last = points[i]; break; }

  const vals = points.map((p) => p.v).filter((v): v is number => v !== null);
  const ymax = niceMax(Math.max(0, ...vals));
  const x = (t: number) => L + (W - L - R) * (t - from) / Math.max(1, to - from);
  const y = (v: number) => T + (H - T - B) * (1 - v / ymax);

  // Each run of points without a gap is one line over its wash.
  const runs: Point[][] = [];
  let run: Point[] = [];
  const flush = () => { if (run.length) runs.push(run); run = []; };
  for (const p of points) {
    if (run.length && p.t - run[run.length - 1].t > gap) flush();
    if (p.v === null) flush(); else run.push(p);
  }
  flush();
  const base = y(0).toFixed(1);

  const nearest = (clientX: number) => {
    const r = svgRef.current!.getBoundingClientRect();
    const t = from + ((clientX - r.left) / r.width * W - L) / (W - L - R) * (to - from);
    let best = -1, bd = Infinity;
    points.forEach((p, i) => { const d = Math.abs(p.t - t); if (d < bd) { bd = d; best = i; } });
    return best;
  };
  const show = (i: number) => {
    if (i < 0 || i >= points.length) return;
    setSel(i);
    setShown(true);
  };
  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'ArrowLeft') { show(Math.max(0, sel - 1)); e.preventDefault(); }
    if (e.key === 'ArrowRight') { show(Math.min(points.length - 1, sel + 1)); e.preventDefault(); }
  };

  const p = shown && sel >= 0 ? points[sel] : null;

  // The tooltip sits over the point, inside the chart.
  useEffect(() => {
    const tip = tipRef.current, s = svgRef.current, b = box.current;
    if (!tip || !s || !b || !p) return;
    const r = s.getBoundingClientRect();
    const left = x(p.t) / W * r.width;
    tip.style.left = Math.min(Math.max(0, left - tip.offsetWidth / 2), r.width - tip.offsetWidth) + 'px';
    tip.style.top = (r.top - b.getBoundingClientRect().top - tip.offsetHeight - 4) + 'px';
  });

  return (
    <div className="chart" ref={box}>
      <div className="title">{title} <span className="now">{last ? fmt(last.v as number) : '—'}</span></div>
      <svg
        ref={svgRef}
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        tabIndex={0}
        aria-label={label}
        onPointerMove={(e: PointerEvent) => show(nearest(e.clientX))}
        onPointerLeave={() => setShown(false)}
        onBlur={() => setShown(false)}
        onFocus={() => show(sel >= 0 ? sel : points.length - 1)}
        onKeyDown={onKey}
      >
        {[0, 0.5, 1].map((g) => {
          const gy = y(ymax * g);
          // A midpoint that rounds to an end, as 0.5 of a count of 1 does, is left unlabelled.
          const skip = g === 0.5 && (fmt(ymax * g) === fmt(0) || fmt(ymax * g) === fmt(ymax));
          return (
            <g key={g}>
              <line x1={L} x2={W - R} y1={gy} y2={gy} className={g === 0 ? 'axis' : 'grid'} />
              {!skip && <text x={L - 4} y={gy + 3} textAnchor="end">{fmt(ymax * g)}</text>}
            </g>
          );
        })}
        <text x={x(from)} y={H - 4} textAnchor="start">{when(from)}</text>
        <text x={x(to)} y={H - 4} textAnchor="end">{when(to)}</text>
        {runs.map((run, i) => {
          const d = run.map((p, j) => (j ? 'L' : 'M') + x(p.t).toFixed(1) + ' ' + y(p.v as number).toFixed(1)).join(' ');
          const area = d + ` L${x(run[run.length - 1].t).toFixed(1)} ${base} L${x(run[0].t).toFixed(1)} ${base} Z`;
          return (
            <g key={i}>
              <path d={area} className="area" />
              <path d={d} className="line" />
            </g>
          );
        })}
        {last && <circle cx={x(last.t)} cy={y(last.v as number)} r={4} className="dot" />}
        {p && <line x1={x(p.t)} x2={x(p.t)} y1={T} y2={H - B} className="cross" />}
        {p && p.v !== null && <circle cx={x(p.t)} cy={y(p.v)} r={4} className="dot" />}
      </svg>
      {p && (
        <div className="tooltip" ref={tipRef}>
          <strong>{p.v === null ? 'No data' : fmt(p.v)}</strong>
          <span>{when(p.t)}</span>
        </div>
      )}
    </div>
  );
}

// HowToReadChart explains the chart's marks.
export function HowToReadChart() {
  return (
    <details className="how">
      <summary>How to read</summary>
      <ul>
        <li><span className="swatch area" />Line: the value over each interval, shaded down to zero.</li>
        <li><span className="swatch gap" />A break in the line: no data for that time.</li>
        <li><span className="swatch cross" />Pointing at a chart shows the value at that time.</li>
      </ul>
    </details>
  );
}
