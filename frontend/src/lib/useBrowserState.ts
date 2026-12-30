'use client';

import { useCallback, useSyncExternalStore } from 'react';

// State kept in the browser, read after the page loads: the static page has
// none of it.
const CHANGED = 'ui-state-change';

function subscribe(on: () => void) {
  window.addEventListener('hashchange', on);
  window.addEventListener(CHANGED, on);
  return () => {
    window.removeEventListener('hashchange', on);
    window.removeEventListener(CHANGED, on);
  };
}

// useHash is the address's fragment, without '#'; set replaces it without
// adding to the history.
export function useHash(): [string, (v: string) => void] {
  const v = useSyncExternalStore(subscribe, () => window.location.hash.slice(1), () => '');
  const set = useCallback((h: string) => {
    history.replaceState(null, '', '#' + h);
    window.dispatchEvent(new Event(CHANGED));
  }, []);
  return [v, set];
}

// useStored is a value remembered in this browser.
export function useStored(key: string): [string | null, (v: string) => void] {
  const v = useSyncExternalStore(subscribe, () => localStorage.getItem(key), () => null);
  const set = useCallback((s: string) => {
    localStorage.setItem(key, s);
    window.dispatchEvent(new Event(CHANGED));
  }, [key]);
  return [v, set];
}
