// Live updates over the server's SSE stream (GET /api/v1/events). Components
// subscribe to named events; the stream is opened once and shared. On any
// transport error the browser's EventSource reconnects automatically, and the
// server replays a full snapshot on the next poll so a missed event self-heals.

import type { FeedbackReceived, ChatChanged } from "./api/client";

export type EventName = "dashboard" | "issue" | "run" | "lock" | "feedback-received" | "rate-limits" | "chat";

type Handler = (data: unknown) => void;

const handlers = new Map<EventName, Set<Handler>>();
let source: EventSource | null = null;

function ensureOpen() {
  if (source) return;
  source = new EventSource("/api/v1/events", { withCredentials: true });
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
