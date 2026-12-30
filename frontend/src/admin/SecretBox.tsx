'use client';

import { useRef, useState } from 'react';

// copyText puts text on the clipboard. Pages reached over plain http have no
// clipboard API, so it falls back to copying the selected text.
async function copyText(text: string, el: HTMLElement | null): Promise<boolean> {
  if (typeof navigator !== 'undefined' && navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // fall through
    }
  }
  if (!el) return false;
  const range = document.createRange();
  range.selectNodeContents(el);
  const sel = window.getSelection();
  sel?.removeAllRanges();
  sel?.addRange(range);
  try {
    return document.execCommand('copy');
  } catch {
    return false;
  }
}

// SecretBox shows a new token's secret until closed. The secret lives only in
// this page's memory.
export function SecretBox({ secret, onClose }: { secret: string; onClose: () => void }) {
  const code = useRef<HTMLElement>(null);
  const [copied, setCopied] = useState<'yes' | 'no' | ''>('');
  return (
    <div className="secret" role="region" aria-label="New token">
      <p>Copy the token now. It is not shown again.</p>
      <div className="value">
        <code ref={code}>{secret}</code>
        <button type="button" onClick={async () => setCopied((await copyText(secret, code.current)) ? 'yes' : 'no')}>
          Copy
        </button>
        <span role="status" className={copied === 'yes' ? 'copied' : 'muted'}>
          {copied === 'yes' ? 'Copied' : copied === 'no' ? 'Select the token and copy it.' : ''}
        </span>
      </div>
      <button type="button" className="close" aria-label="Hide the token" title="Hide the token" onClick={onClose}>
        ×
      </button>
    </div>
  );
}
