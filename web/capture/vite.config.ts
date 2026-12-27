import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vite';

const here = (path: string) => fileURLToPath(new URL(path, import.meta.url));

// review-capture.js: one IIFE the box's pages load from the app's origin (see review-capture.ts).
export default defineConfig({
  resolve: {
    alias: [{ find: /^@parallelpreview\/review\/capture$/, replacement: here('../../packages/review/src/capture.ts') }],
  },
  build: {
    outDir: here('../dist'),
    emptyOutDir: false,
    lib: { entry: here('review-capture.ts'), name: 'psbxReviewCapture', formats: ['iife'], fileName: () => 'review-capture.js' },
  },
});
