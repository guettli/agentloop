<script lang="ts">
  // Visible health indicator for the shared SSE stream (issue #907). Renders
  // nothing while the stream is live — the point is a diagnostic that
  // surfaces the moment the connection drops so a stale page cannot be
  // mistaken for silence from the backend.
  //
  // The "reconnecting" state is delayed by a short grace period so a
  // brief blip during a page transition does not flash a banner at the
  // user; a genuine proxy stall keeps the state past the grace and the
  // banner appears.

  import { onMount } from "svelte";
  import { onSSEStatus, type SSEStatus } from "./sse";

  const RECONNECT_GRACE_MS = 2000;

  let status = $state<SSEStatus>("connecting");
  let visible = $state(false);
  let graceTimer: ReturnType<typeof setTimeout> | undefined;

  onMount(() => {
    const off = onSSEStatus((s) => {
      status = s;
      if (graceTimer) clearTimeout(graceTimer);
      if (s === "live") {
        visible = false;
        return;
      }
      // Delay the banner so the initial "connecting" state (which resolves
      // in a few hundred ms on a healthy server) does not blink onto the
      // page for every page load.
      graceTimer = setTimeout(() => (visible = true), RECONNECT_GRACE_MS);
    });
    return () => {
      off();
      if (graceTimer) clearTimeout(graceTimer);
    };
  });

  const label = $derived(
    status === "offline"
      ? "Live updates offline — reconnecting…"
      : status === "reconnecting"
      ? "Live updates reconnecting…"
      : "Connecting to live updates…",
  );
  const cls = $derived(status === "offline" ? "offline" : "reconnecting");
</script>

{#if visible}
  <div class="sse-status {cls}" role="status" aria-live="polite">
    <span class="dot"></span>
    <span>{label}</span>
    <span class="muted">The page auto-refreshes every 15s until the stream is back.</span>
  </div>
{/if}

<style>
  .sse-status {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.35rem 0.75rem;
    font-size: 0.85rem;
    border-bottom: 1px solid transparent;
  }
  .sse-status.reconnecting {
    background: #fff7e0;
    color: #5a3d00;
    border-bottom-color: #e3c870;
  }
  .sse-status.offline {
    background: #fde7e7;
    color: #6b0f0f;
    border-bottom-color: #e0a3a3;
  }
  .dot {
    display: inline-block;
    width: 0.55rem;
    height: 0.55rem;
    border-radius: 50%;
    background: currentColor;
    opacity: 0.65;
  }
  .sse-status.offline .dot {
    background: #b03030;
    opacity: 1;
  }
  .muted {
    opacity: 0.7;
    margin-left: auto;
  }
</style>
