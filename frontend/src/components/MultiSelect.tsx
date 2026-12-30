'use client';

import { useEffect, useId, useRef, useState } from 'react';

interface Props {
  label: string;
  options: string[];
  value: string[];
  onChange: (v: string[]) => void;
  placeholder?: string;
}

// MultiSelect: a button that opens a list of checkboxes.
export function MultiSelect({ label, options, value, onChange, placeholder = 'Choose' }: Props) {
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const id = useId();

  useEffect(() => {
    if (!open) return;
    const away = (e: MouseEvent) => {
      if (root.current && !root.current.contains(e.target as Node)) setOpen(false);
    };
    const esc = (e: KeyboardEvent) => { if (e.key === 'Escape') setOpen(false); };
    document.addEventListener('mousedown', away);
    document.addEventListener('keydown', esc);
    return () => {
      document.removeEventListener('mousedown', away);
      document.removeEventListener('keydown', esc);
    };
  }, [open]);

  const chosen = options.filter((o) => value.includes(o));
  const summary = chosen.length === 0 ? placeholder : chosen.length <= 2 ? chosen.join(', ') : `${chosen.length} models`;
  const toggle = (o: string) => onChange(value.includes(o) ? value.filter((v) => v !== o) : [...value, o]);

  return (
    <div className="multi" ref={root}>
      <button
        type="button"
        className="multi-button"
        aria-label={`${label}: ${summary}`}
        aria-expanded={open}
        aria-controls={id}
        onClick={() => setOpen(!open)}
      >
        <span className={chosen.length ? undefined : 'muted'}>{summary}</span>
      </button>
      {open && (
        <div className="multi-list" id={id} role="group" aria-label={label}>
          {options.length === 0 && <p className="muted">No models are configured.</p>}
          {options.map((o) => (
            <label key={o}>
              <input type="checkbox" checked={value.includes(o)} onChange={() => toggle(o)} />
              {o}
            </label>
          ))}
          {options.length > 1 && (
            <div className="multi-actions">
              <button type="button" className="link" onClick={() => onChange([...options])}>All</button>
              <button type="button" className="link" onClick={() => onChange([])}>None</button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
