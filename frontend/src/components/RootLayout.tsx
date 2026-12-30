import type { ReactNode } from 'react';
import '@/app/globals.css';
import { Providers } from './Providers';

export function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body>
        <Providers>{children}</Providers>
      </body>
    </html>
  );
}
