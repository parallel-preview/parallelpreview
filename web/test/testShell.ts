// The shell the tests run the screens in: the standalone app's, with fixed addresses (two app domains
// whose links open in the app, the API on the same origin). Importing it (again, after vi.resetModules)
// configures the shell with the review package as loaded at that moment, mocks included.
import { standaloneShell } from '../app/shell';
import { configureShell } from '../src/shell';
import { idleVoice } from '../src/shell/idleVoice';

configureShell({
  ...standaloneShell,
  config: { apiOrigin: '', appOrigin: 'https://app.example.com', appHosts: ['app.example.com', 'app.example.org'], environment: 'test', cashSign: '$' },
  getAppInfo: () => ({ version: 'test', runtime: 'web' }),
  // An app with speech, that hears nothing
  voice: { ...idleVoice, unavailable: undefined },
});
