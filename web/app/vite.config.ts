/// <reference types="vitest/config" />
import { fileURLToPath } from 'node:url';
import { readFileSync } from 'node:fs';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';
import svgr from 'vite-plugin-svgr';

const here = (path: string) => fileURLToPath(new URL(path, import.meta.url));
const { version } = JSON.parse(readFileSync(here('../package.json'), 'utf8')) as { version: string };

// The standalone web app (app/index.html), built into dist/.
// `npm run dev` proxies /v1 to the server at PP_SERVER (default http://localhost:7373).
export default defineConfig({
  root: here('.'),
  plugins: [react(), tailwindcss(), svgr({ include: '**/*.svg?react' })],
  define: { __PP_VERSION__: JSON.stringify(version) },
  resolve: {
    alias: [
      // Work on the review package's source, not its build
      { find: /^@parallelpreview\/review\/capture$/, replacement: here('../../packages/review/src/capture.ts') },
      { find: /^@parallelpreview\/review\/ui$/, replacement: here('../../packages/review/src/ui/index.ts') },
      { find: /^@parallelpreview\/review\/draft-canvas$/, replacement: here('../../packages/review/src/draftCanvas/index.ts') },
      { find: /^@parallelpreview\/review$/, replacement: here('../../packages/review/src/index.ts') },
    ],
  },
  server: {
    proxy: { '/v1': { target: process.env.PP_SERVER || 'http://localhost:7373', changeOrigin: true, ws: true } },
  },
  build: {
    outDir: here('../dist'),
    emptyOutDir: true,
  },
  test: {
    root: here('..'),
    include: ['src/**/*.test.{ts,tsx}', 'test/**/*.test.{ts,tsx}'],
    environment: 'node',
    setupFiles: [here('../test/setup.ts')],
    server: { deps: { inline: ['@parallelpreview/review'] } },
  },
});
