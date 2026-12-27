// modern-screenshot reads the browser at load time: load it only when a screenshot is taken, so importing the package works anywhere.
const screenshot = () => import('modern-screenshot');

// Render the currently visible part of the page as a JPEG. The browser cannot read its own pixels, so the DOM is redrawn.
// Used by review-capture.js on product pages and by the host app when it screenshots itself.
// The recording bar (data-review-chrome) and the laser pointer (data-review-laser) are left out.

function pageBackground(): string {
  for (const element of [document.body, document.documentElement]) {
    const color = element && getComputedStyle(element).backgroundColor;
    if (color && color !== 'transparent' && !/rgba\(.*,\s*0\)$/.test(color)) return color;
  }
  return '#ffffff';
}

// Keep image memory at the size actually visible: the renderer fetches every image on the page and decodes it at full size.
// A single phone camera photo decodes to tens of MB, and decoding a whole page at once makes iPhone kill the app's view.
// Images that are only off screen become empty boxes of the same size (the original is not fetched); visible ones are
// shrunk to their on-screen size times the screenshot scale.
const BLANK_IMAGE = 'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7';
// Safari often misses images on the first draw, so the renderer redraws once per image on the page, waiting 100ms+ each
// time. A long list of cards with hundreds of images would take tens of seconds; off-screen images are already blank
// boxes, and this caps the rest.
const MAX_REDRAWS = 20;
type Box = { width: number; height: number };

function readAsDataUrl(blob: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result));
    reader.onerror = () => reject(reader.error);
    reader.readAsDataURL(blob);
  });
}

async function shrinkImage(url: string, box: Box, scale: number): Promise<string | false> {
  const response = await fetch(url, { signal: AbortSignal.timeout?.(15000) });
  if (!response.ok) return false;
  const blob = await response.blob();
  const bitmap = await createImageBitmap(blob);
  try {
    const ratio = Math.min(1, Math.max(box.width * scale / bitmap.width, box.height * scale / bitmap.height));
    if (ratio >= 1) return await readAsDataUrl(blob);
    const canvas = document.createElement('canvas');
    canvas.width = Math.max(1, Math.round(bitmap.width * ratio));
    canvas.height = Math.max(1, Math.round(bitmap.height * ratio));
    canvas.getContext('2d')?.drawImage(bitmap, 0, 0, canvas.width, canvas.height);
    const small = await new Promise<Blob | null>((resolve) => canvas.toBlob(resolve, blob.type === 'image/jpeg' ? 'image/jpeg' : 'image/png', 0.9));
    canvas.width = canvas.height = 0;
    return small ? await readAsDataUrl(small) : false;
  } finally {
    bitmap.close();
  }
}

// display:none subtrees (hidden tabs, closed panels) neither draw nor take space, so they are not cloned.
// Only HTML elements are checked: SVG definitions such as gradients and clip paths never draw themselves but must stay for
// the shapes that reference them.
function hidden(node: Node): boolean {
  if (node.nodeType !== Node.ELEMENT_NODE || node.nodeName === 'HEAD') return false;
  const element = node as Element;
  if (element.namespaceURI !== 'http://www.w3.org/1999/xhtml') return false;
  return (element.ownerDocument.defaultView || window).getComputedStyle(element).display === 'none';
}

// The visible part: the cloned page is shifted up by the page scroll and cropped to the window (iframe) size.
// Page scroll is applied with position:relative, not transform: a transform would move position:fixed bottom navigation
// bars along with the page.
// Inner scrolling includes same-origin iframes and shadow roots: the renderer clones their content, so their scroll
// positions must be kept too.
export async function shootViewport(): Promise<Blob> {
  const scale = Math.min(2, window.devicePixelRatio || 1);
  const scrolled: Element[] = [];
  // Image URLs: visible ones keep their largest displayed size; those only off screen or hidden are tracked separately
  const shown = new Map<string, Box>();
  const offscreen = new Set<string>();
  const noteImage = (image: HTMLImageElement) => {
    const view = image.ownerDocument.defaultView || window;
    const rect = image.getBoundingClientRect();
    const visible = rect.width > 0 && rect.height > 0 && rect.right > 0 && rect.bottom > 0 && rect.left < view.innerWidth && rect.top < view.innerHeight;
    for (const url of new Set([image.currentSrc, image.src])) {
      if (!url || url.startsWith('data:')) continue;
      if (!visible) { offscreen.add(url); continue; }
      const seen = shown.get(url);
      shown.set(url, { width: Math.max(seen?.width ?? 0, rect.width), height: Math.max(seen?.height ?? 0, rect.height) });
    }
  };
  // Decode one image at a time, so peak memory is one original image rather than the whole page
  let decoding: Promise<unknown> = Promise.resolve();
  const fetchImage = (url: string): Promise<string | false> => {
    const box = shown.get(url);
    if (!box) return Promise.resolve(false);
    const work = decoding.then(() => shrinkImage(url, box, scale)).catch(() => false as const);
    decoding = work;
    return work;
  };
  const collect = (root: Document | ShadowRoot) => {
    for (const element of Array.from(root.querySelectorAll('*'))) {
      if (element.tagName === 'IMG') noteImage(element as HTMLImageElement);
      // The main page's scroll is handled by `style` below; an embedded document's page scroll is recorded on its own <html>.
      if (element === element.ownerDocument.scrollingElement) {
        if (element.ownerDocument !== document && (element.scrollTop || element.scrollLeft)) {
          element.ownerDocument.documentElement.setAttribute('data-psbx-viewport-scroll', `${element.scrollLeft},${element.scrollTop}`);
          scrolled.push(element.ownerDocument.documentElement);
        }
      } else if (element.scrollTop || element.scrollLeft) {
        element.setAttribute('data-psbx-scroll', `${element.scrollLeft},${element.scrollTop}`);
        scrolled.push(element);
      }
      if (element.shadowRoot) collect(element.shadowRoot);
      if (element.tagName === 'IFRAME') {
        // A cross-origin iframe's DOM is unreadable; like the renderer, only readable documents are handled.
        try {
          const child = (element as HTMLIFrameElement).contentDocument;
          if (child) collect(child);
        } catch { /* cross-origin frame */ }
      }
    }
  };
  try {
    collect(document);
    // clientWidth/clientHeight, so the product's own scrollbar gutter is not drawn.
    // Before starting, the renderer waits for every img on the page to load and decode: off-screen lazy images that have
    // not loaded wait until the timeout (30s), and loaded originals are decoded in full. Visible images are fetched by
    // fetchImage, so the context is created on an empty node and switched to the page afterwards.
    const { createContext, domToBlob } = await screenshot();
    const context = await createContext<Node>(document.createElement('div'), {
      autoDestruct: true,
      width: document.documentElement.clientWidth || window.innerWidth,
      height: document.documentElement.clientHeight || window.innerHeight,
      scale,
      backgroundColor: pageBackground(),
      type: 'image/jpeg',
      quality: 0.9,
      style: { position: 'relative', top: `${-window.scrollY}px`, left: `${-window.scrollX}px` },
      // The recording bar and laser pointer layer stay out of the screenshot
      filter: (node) => !(node instanceof Element && node.matches('[data-review-chrome], [data-review-laser]')) && !hidden(node),
      fetchFn: fetchImage,
      onCloneEachNode: (cloned) => {
        if (cloned.nodeName !== 'IMG') return;
        const image = cloned as HTMLImageElement;
        if (offscreen.has(image.src) && !shown.has(image.src)) {
          image.srcset = '';
          image.src = BLANK_IMAGE;
          image.setAttribute('data-psbx-offscreen', '');
        }
      },
      onEmbedNode: () => { context.drawImageCount = Math.min(context.drawImageCount, MAX_REDRAWS); },
      onCloneNode: (root) => {
        if (!(root instanceof Element)) return;
        // Off-screen images become empty boxes with the cloned size and border styles, and do not count toward Safari's
        // redraws
        for (const image of Array.from(root.querySelectorAll<HTMLElement>('img[data-psbx-offscreen]'))) {
          const box = image.ownerDocument.createElement('span');
          box.style.cssText = image.style.cssText;
          if (!box.style.display || box.style.display === 'inline') box.style.display = 'inline-block';
          image.replaceWith(box);
        }
        for (const element of Array.from(root.querySelectorAll<HTMLElement>('[data-psbx-viewport-scroll]'))) {
          const [left, top] = (element.getAttribute('data-psbx-viewport-scroll') || '').split(',').map(Number);
          element.removeAttribute('data-psbx-viewport-scroll');
          element.style.position = 'relative';
          element.style.left = `${-left}px`;
          element.style.top = `${-top}px`;
        }
        for (const element of Array.from(root.querySelectorAll<HTMLElement>('[data-psbx-scroll]'))) {
          const [left, top] = (element.getAttribute('data-psbx-scroll') || '').split(',').map(Number);
          element.removeAttribute('data-psbx-scroll');
          for (const child of Array.from(element.children) as HTMLElement[]) {
            const current = child.style.transform && child.style.transform !== 'none' ? ` ${child.style.transform}` : '';
            child.style.transform = `translate(${-left}px, ${-top}px)${current}`;
          }
        }
      },
    });
    context.node = document.documentElement;
    return await domToBlob(context);
  } finally {
    scrolled.forEach((element) => {
      element.removeAttribute('data-psbx-scroll');
      element.removeAttribute('data-psbx-viewport-scroll');
    });
  }
}
