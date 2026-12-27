// Unit tests run the screens in the standalone app's shell (testShell.ts); a test that needs another value
// mocks '../src/shell' over it, one that swaps a review component mocks it in packages/review and reloads.
import './testShell';

// jsdom has no matchMedia: layout checks read it on load
if (typeof window !== 'undefined' && typeof window.matchMedia !== 'function') {
  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    value: (query: string) => ({
      matches: false, media: query, onchange: null,
      addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false,
    }),
  });
}
