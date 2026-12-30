import '@testing-library/jest-dom/vitest';
import { cleanup } from '@testing-library/react';
import { afterEach } from 'vitest';

// Vitest does not unmount between cases, so without this a getByText
// that should match once matches every copy left behind by earlier
// cases -- which fails as "multiple elements" rather than as the thing
// actually being tested.
afterEach(cleanup);

// jsdom has no ResizeObserver; charts only need it to exist.
if (!('ResizeObserver' in globalThis)) {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}
