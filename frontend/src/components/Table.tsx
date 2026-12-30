'use client';

import { useMemo, useState, type ReactNode } from 'react';

// A column sorts by value; text is what the filter searches and the cell
// shows, unless cell draws it.
export interface Column<T> {
  label: string;
  value: (row: T) => string | number | null | undefined;
  text?: (row: T) => string;
  cell?: (row: T) => ReactNode;
  num?: boolean;
  wrap?: boolean;
}

interface Props<T> {
  rows: T[];
  columns: Column<T>[];
  rowKey: (row: T, i: number) => string;
  // search is the text in the filter box; filter is any other narrowing.
  search?: string;
  filter?: (row: T) => boolean;
  sort?: number;
  desc?: boolean;
  empty?: string;
  // Shown with the message when filters hide every row.
  onClearFilters?: () => void;
  showCount?: boolean;
  label?: string;
}

const count = (n: number) => (n === 1 ? '1 row' : `${n} rows`);

function cellText<T>(c: Column<T>, r: T): string {
  if (c.text) return c.text(r);
  const v = c.value(r);
  return v === null || v === undefined ? '—' : String(v);
}

// Table: every column sorts, the filters above it narrow the rows.
export function Table<T>({
  rows, columns, rowKey, search = '', filter, sort = 0, desc = false, empty = 'Nothing yet.',
  onClearFilters, showCount = false, label,
}: Props<T>) {
  const [sortCol, setSortCol] = useState(sort);
  const [dir, setDir] = useState(desc ? -1 : 1);

  const shown = useMemo(() => {
    let out = filter ? rows.filter(filter) : rows;
    const q = search.trim().toLowerCase();
    if (q) out = out.filter((r) => columns.some((c) => cellText(c, r).toLowerCase().includes(q)));
    const c = columns[sortCol];
    return out.slice().sort((a, b) => {
      const x = c.value(a), y = c.value(b);
      const xn = x === null || x === undefined, yn = y === null || y === undefined;
      if (xn || yn) return xn === yn ? 0 : xn ? 1 : -1; // blanks last
      if (typeof x === 'number' && typeof y === 'number') return (x - y) * dir;
      return String(x).localeCompare(String(y), undefined, { numeric: true }) * dir;
    });
  }, [rows, columns, filter, search, sortCol, dir]);

  const click = (i: number) => {
    if (i === sortCol) setDir(-dir);
    else {
      setSortCol(i);
      setDir(columns[i].num ? -1 : 1);
    }
  };

  return (
    <>
      <div className="table-wrap">
        <table aria-label={label}>
          <thead>
            <tr>
              {columns.map((c, i) => (
                <th
                  key={i}
                  scope="col"
                  className={c.num ? 'num' : undefined}
                  aria-sort={i === sortCol ? (dir > 0 ? 'ascending' : 'descending') : undefined}
                >
                  <button type="button" onClick={() => click(i)}>{c.label}</button>
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {shown.map((r, ri) => (
              <tr key={rowKey(r, ri)}>
                {columns.map((c, i) => (
                  <td key={i} className={c.num ? 'num' : c.wrap ? 'wrap' : undefined}>
                    {c.cell ? c.cell(r) : cellText(c, r)}
                  </td>
                ))}
              </tr>
            ))}
            {shown.length === 0 && (
              <tr>
                <td colSpan={columns.length} className="empty">
                  {rows.length ? (
                    <>
                      No rows match the filter.
                      {onClearFilters && (
                        <> <button type="button" className="link" onClick={onClearFilters}>Show all</button></>
                      )}
                    </>
                  ) : empty}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      {showCount && rows.length > 0 && (
        <p className="count">
          {shown.length === rows.length ? count(rows.length) : `${shown.length} of ${count(rows.length)}`}
        </p>
      )}
    </>
  );
}
