import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { Table, type Column } from './Table';

interface Row { name: string; n: number | null }
const cols: Column<Row>[] = [
  { label: 'Name', value: (r) => r.name },
  { label: 'Count', value: (r) => r.n, num: true },
];
const rows: Row[] = [{ name: 'b', n: 2 }, { name: 'a10', n: null }, { name: 'a9', n: 5 }];
const names = () => screen.getAllByRole('row').slice(1).map((r) => within(r).getAllByRole('cell')[0].textContent);

describe('Table', () => {
  it('sorts by any column, blanks last', async () => {
    const user = userEvent.setup();
    render(<Table rows={rows} columns={cols} rowKey={(r) => r.name} />);
    expect(names()).toEqual(['a9', 'a10', 'b']);
    await user.click(screen.getByRole('button', { name: 'Count' }));
    expect(names()).toEqual(['a9', 'b', 'a10']);
    expect(screen.getByRole('columnheader', { name: 'Count' })).toHaveAttribute('aria-sort', 'descending');
    await user.click(screen.getByRole('button', { name: 'Count' }));
    expect(names()).toEqual(['b', 'a9', 'a10']);
  });

  it('offers to clear filters that hide every row', async () => {
    const clear = vi.fn();
    const user = userEvent.setup();
    render(<Table rows={rows} columns={cols} rowKey={(r) => r.name} search="zzz" onClearFilters={clear} showCount />);
    expect(screen.getByText(/No rows match the filter/)).toBeInTheDocument();
    expect(screen.getByText('0 of 3 rows')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: 'Show all' }));
    expect(clear).toHaveBeenCalled();
  });

  it('counts one row as a row', () => {
    render(<Table rows={[rows[0]]} columns={cols} rowKey={(r) => r.name} showCount />);
    expect(screen.getByText('1 row')).toBeInTheDocument();
  });
});
