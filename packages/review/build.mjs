// Builds dist/: ES modules for bundlers and Node (JSON inlined, dependencies left as imports), and .d.ts from tsc.
import { build } from 'esbuild';
import { cpSync, readFileSync } from 'node:fs';

const pkg = JSON.parse(readFileSync(new URL('./package.json', import.meta.url), 'utf8'));
const external = [...Object.keys(pkg.dependencies || {}), ...Object.keys(pkg.peerDependencies || {})].flatMap((name) => [name, `${name}/*`]);

await build({
  entryPoints: { index: 'src/index.ts', 'ui/index': 'src/ui/index.ts', 'draftCanvas/index': 'src/draftCanvas/index.ts', capture: 'src/capture.ts' },
  outdir: 'dist',
  bundle: true,
  splitting: true,
  format: 'esm',
  platform: 'browser',
  target: 'es2022',
  jsx: 'automatic',
  sourcemap: true,
  // Stylesheets stay imports, next to the module that needs them: the app's bundler decides how they reach the page
  external: [...external, '*.css'],
  logLevel: 'warning',
});

cpSync('src/draftCanvas/draftCanvas.css', 'dist/draftCanvas/draftCanvas.css');
