// The MCP Apps page (ui://takeover/view) of the standalone app: built into one HTML file with its JS and CSS
// inlined (app/vite.config.ts), which the server serves as the content of ui://takeover/<id>.
import '../app/shell';
import '../app/styles.css';
import { startMcpTakeover } from '../src/mcp-app/takeoverApp';

startMcpTakeover(document.getElementById('root')!);
