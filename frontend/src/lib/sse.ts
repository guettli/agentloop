// Live updates over the server's SSE stream (GET /api/v1/events). Components
// subscribe to named events; the stream is opened once and shared. On any
// transport error the browser's EventSource reconnects automatically, and the
// server replays a full snapshot on the next poll so a missed event self-heals.
//
// sseStatus exposes the transport health to components so the SPA can (a)
// render a visible indicator when the stream is not live and (b) fall back to
// REST polling while it is not — otherwise a reverse proxy that buffers
// text/event-stream leaves the page silently stale, which was the report
// behind issue #907.

import type { FeedbackReceived, ChatChanged } from "./api/client";

export type EventName = "dashboard" | "issue" | "run" | "lock" | "feedback-received" | "rate-limits" | "chat";

// SSEStatus reflects the current health of the shared EventSource. "connecting"
// is the initial state before the first `open`; "live" is set on `open`;
// "reconnecting" and "offline" are set on `error` depending on readyState.
export type SSEStatus = "connecting" | "live" | "reconnecting" | "offline";

// sseStatus is Svelte's $state-backed value the SPA reads for the indicator
// and the fallback poll. Kept as a getter/setter pair so callers can observe
// it reactively via the exported `sseStatusValue()` helper without importing
// Svelte 5 rune syntax into a plain .ts module.
let _status: SSEStatus = "connecting";
const statusListeners = new Set<(s: SSEStatus) => void>();
function setStatus(next: SSEStatus) {
  if (_status === next) return;
  _status = next;
  for (const l of statusListeners) l(next);
}
export function sseStatusValue(): SSEStatus {
  return _status;
}
export function onSSEStatus(handler: (s: SSEStatus) => void): () => void {
  statusListeners.add(handler);
  handler(_status);
  return () => statusListeners.delete(handler);
}

type Handler = (data: unknown) => void;

const handlers = new Map<EventName, Set<Handler>>();
let source: EventSource | null = null;

function ensureOpen() {
  if (source) return;
  source = new EventSource("/api/v1/events", { withCredentials: true });
  source.onopen = () => setStatus("live");
  source.onerror = () => {
    // EventSource.readyState: 0=CONNECTING, 1=OPEN, 2=CLOSED. The browser
    // reconnects automatically from CLOSED unless the server sent a fatal
    // response, so "offline" is a hint rather than a permanent state — the
    // fallback poll takes over and the indicator flips back to "live" as
    // soon as onopen fires again.
    if (source?.readyState === EventSource.CLOSED) {
      setStatus("offline");
    } else {
      setStatus("reconnecting");
    }
  };
  const names: EventName[] = ["dashboard", "issue", "run", "lock", "feedback-received", "rate-limits", "chat"];
  for (const name of names) {
    source.addEventListener(name, (ev) => {
      const set = handlers.get(name);
      if (!set || set.size === 0) return;
      let data: unknown = undefined;
      try {
        data = JSON.parse((ev as MessageEvent).data);
      } catch {
        data = undefined;
      }
      for (const h of set) h(data);
    });
  }
}

// on subscribes handler to event and returns an unsubscribe function.
export function on(event: EventName, handler: Handler): () => void {
  ensureOpen();
  let set = handlers.get(event);
  if (!set) {
    set = new Set();
    handlers.set(event, set);
  }
  set.add(handler);
  return () => set!.delete(handler);
}

export type { FeedbackReceived, ChatChanged };
