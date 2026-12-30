import nextPlugin from 'eslint-config-next';

const config = [
  ...nextPlugin,
  {
    ignores: ['.next/**', 'out/**', 'dist/**', 'node_modules/**', 'next-env.d.ts'],
  },
];

export default config;
