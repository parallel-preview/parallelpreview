import type { Route } from './router';

// The box page and the design page are detail pages of home (home.detail of registerScreen 'home'): on phones they slide in from the right over the list and swipe right back to it (the usual list / detail pattern); on wide screens they cover the whole window.
export interface BoxDetailState {
  // Swipe right back to the list: only for pages whose back button already returns to the list (box page, live screen); takeover, use it, and screenshots & recordings go back to the box page, so not for them
  swipeBack: boolean;
  // No slide for use it: the product layer (the app's native view, or the browser iframe layer) sits on top of body, positioned by the measured product area, and can't follow a slide; it is placed and removed directly
  slide: boolean;
}

// boxDetailOf — how this URL is presented in the detail page; null when it isn't a box page or design page (detail page closed).
export function boxDetailOf(route: Route): BoxDetailState | null {
  // The design page's back button returns to the list, so it swipes back like the box page
  if (route.name === 'design') return { swipeBack: true, slide: true };
  if (route.name !== 'box') return null;
  return { swipeBack: !route.token && !route.media && route.view !== 'use', slide: route.view !== 'use' };
}
