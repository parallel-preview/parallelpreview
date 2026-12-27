import { fileURLToPath } from 'node:url';
import { defineConfig, mergeConfig, type UserConfig } from 'vite';
import { viteSingleFile } from 'vite-plugin-singlefile';
import app from '../app/vite.config';

const here = (path: string) => fileURLToPath(new URL(path, import.meta.url));

// The MCP Apps page: one HTML file with its JS and CSS inlined (dist/mcp-app/takeover.html), which the
// server serves as the content of ui://takeover/<id>.
export default mergeConfig(app as UserConfig, defineConfig({
  root: here('.'),
  plugins: [viteSingleFile()],
  build: { outDir: here('../dist/mcp-app'), emptyOutDir: true, rollupOptions: { input: here('takeover.html') } },
}));
