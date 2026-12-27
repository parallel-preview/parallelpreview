// The standalone web app. The shell goes first: every screen module reads it when it loads.
import './shell';
import './styles.css';
import { StrictMode, type ComponentType } from 'react';
import { createRoot } from 'react-dom/client';
import { adoptTokenFromFragment, readToken } from './session';

// Pages anyone with the link opens (no sign-in): each one loads on its own, like on the hosted service.
const PUBLIC_PAGES: { test: (path: string, search: URLSearchParams) => boolean; load: () => Promise<ComponentType> }[] = [
  // Signed in, a draft's link opens in the app: with the way back, the final button and no name to leave.
  { test: (p) => /^\/design\/dsg_[A-Za-z0-9_-]+\/?$/.test(p) && !readToken(), load: () => import('../src/pages/PublicDesignPage').then((m) => m.PublicDesignPage) },
  { test: (p, q) => /^\/box\/[A-Za-z0-9_-]+\/?$/.test(p) && q.has('t'), load: () => import('../src/pages/PublicTakeoverPage').then((m) => m.PublicTakeoverPage) },
  { test: (p) => p.startsWith('/review/'), load: () => import('../src/pages/PublicReviewPage').then((m) => m.PublicReviewPage) },
  { test: (p) => /^\/connected\/?$/.test(p), load: () => import('../src/pages/ConnectedPage').then((m) => m.ConnectedPage) },
  { test: (p) => /^\/m\/[A-Za-z0-9_-]+\/?$/.test(p), load: () => import('../src/pages/HandoffPage').then((m) => m.HandoffPage) },
];

async function start() {
  adoptTokenFromFragment();
  const search = new URLSearchParams(location.search);
  const publicPage = PUBLIC_PAGES.find((page) => page.test(location.pathname, search));
  const Page = publicPage ? await publicPage.load() : (await import('./App')).App;
  createRoot(document.getElementById('root')!).render(<StrictMode><Page /></StrictMode>);
}

void start();
