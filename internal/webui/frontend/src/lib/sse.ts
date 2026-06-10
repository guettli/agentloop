// Single shared EventSource subscription to /api/v1/events. The Go server
// fans one snapshot of `dashboard`, `issue`, `run` and `lock` events out to
// every connected client; we mirror that fan-out into a per-event-name map
// of Svelte runes so every page that calls live*() reads from the same
// underlying connection.
//
// The connection is lazy: the first subscriber starts the EventSource, and
// the last unsubscribe closes it after a short grace period so route
// transitions do not flap the stream.
import type {
  DashboardView,
  GlobalLockView,
  IssueView,
  RunView,
} from "./api";

export type LiveDashboard = DashboardView;
export type LiveIssue = IssueView;
export type LiveRun = RunView;
export type LiveLock = GlobalLockView;

type EventMap = {
  dashboard: LiveDashboard;
  issue: LiveIssue;
  run: LiveRun;
  lock: LiveLock;
};

type Listener<K extends keyof EventMap> = (data: EventMap[K]) => void;

const listeners: { [K in keyof EventMap]: Set<Listener<K>> } = {
  dashboard: new Set(),
  issue: new Set(),
  run: new Set(),
  lock: new Set(),
};

let source: EventSource | null = null;
let connected = false;
let closeTimer: ReturnType<typeof setTimeout> | null = null;

// startStream opens the EventSource and wires the four typed handlers. The
// generic EventSource.onmessage is intentionally unused: every event the
// server emits carries a name (`event:` field) so the SPA's discriminator
// matches the spec.
function startStream(): void {
  if (source) return;
  source = new EventSource("/api/v1/events");
  connected = false;
  source.onopen = () => {
    connected = true;
  };
  source.onerror = () => {
    // EventSource auto-reconnects with backoff; we just surface "not
    // connected" so the badge in the navbar can show a stale indicator.
    connected = false;
  };
  for (const name of ["dashboard", "issue", "run", "lock"] as const) {
    source.addEventListener(name, (ev) => {
      try {
        const data = JSON.parse((ev as MessageEvent).data) as EventMap[
          typeof name
        ];
        // Type-system gymnastics: TS cannot prove the listener set matches
        // the parsed payload without a per-name switch, so cast at the
        // narrow boundary.
        (listeners[name] as Set<Listener<typeof name>>).forEach((fn) =>
          fn(data),
        );
      } catch {
        /* malformed event — server bug or proxy meddling, ignore */
      }
    });
  }
}

function stopStream(): void {
  if (!source) return;
  source.close();
  source = null;
  connected = false;
}

function maybeShutdown(): void {
  const empty =
    listeners.dashboard.size === 0 &&
    listeners.issue.size === 0 &&
    listeners.run.size === 0 &&
    listeners.lock.size === 0;
  if (!empty) return;
  if (closeTimer) clearTimeout(closeTimer);
  // Brief debounce so navigating between two pages that both want the
  // stream does not tear it down between unmount and mount.
  closeTimer = setTimeout(() => {
    closeTimer = null;
    const stillEmpty =
      listeners.dashboard.size === 0 &&
      listeners.issue.size === 0 &&
      listeners.run.size === 0 &&
      listeners.lock.size === 0;
    if (stillEmpty) stopStream();
  }, 500);
}

// subscribe wires fn to receive every event of the named kind, returning an
// unsubscribe callback. The caller is responsible for invoking the return
// value from $effect's cleanup so the listener is removed on unmount.
export function subscribe<K extends keyof EventMap>(
  name: K,
  fn: Listener<K>,
): () => void {
  if (closeTimer) {
    clearTimeout(closeTimer);
    closeTimer = null;
  }
  startStream();
  (listeners[name] as Set<Listener<K>>).add(fn);
  return () => {
    (listeners[name] as Set<Listener<K>>).delete(fn);
    maybeShutdown();
  };
}

export function isConnected(): boolean {
  return connected;
}
