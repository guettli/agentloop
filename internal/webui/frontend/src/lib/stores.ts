// Global UI state shared across routes. Svelte 5 runes work inside .svelte
// modules; .ts modules drive the same reactivity through a tiny
// hand-rolled writable so any component that imports `flash` gets a
// notification.

type Subscriber<T> = (value: T) => void;

interface Writable<T> {
  get(): T;
  set(v: T): void;
  subscribe(fn: Subscriber<T>): () => void;
}

function writable<T>(initial: T): Writable<T> {
  let value = initial;
  const subs = new Set<Subscriber<T>>();
  return {
    get: () => value,
    set: (v: T) => {
      value = v;
      subs.forEach((fn) => fn(value));
    },
    subscribe(fn) {
      subs.add(fn);
      fn(value);
      return () => subs.delete(fn);
    },
  };
}

// Flash banner above the page content. Pages or the auth helpers `set` a
// string to surface a transient notice; Layout.svelte renders it and
// auto-clears on the next route change.
export interface FlashMessage {
  kind: "info" | "success" | "warning" | "danger";
  text: string;
}

export const flash = writable<FlashMessage | null>(null);

export function setFlash(kind: FlashMessage["kind"], text: string): void {
  flash.set({ kind, text });
}

export function clearFlash(): void {
  flash.set(null);
}

// currentUser is null until the SPA confirms a session — by trying any
// authenticated endpoint and reading the username out of the response.
// The dashboard does this on first paint and stashes the result here so
// other pages do not re-fetch.
export const currentUser = writable<string | null>(null);
