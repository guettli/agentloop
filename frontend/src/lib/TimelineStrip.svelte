<script lang="ts">
  // TimelineStrip renders the per-issue history block (issue #502): one row
  // per wait segment, each tagged with the reason the issue was waiting.
  // The list is wrapped in a <details> so it stays collapsed until the user
  // expands it — same UX the issue body's agentloop:timeline managed block
  // provides on the forge side.

  import type { TimelineSegment } from "./api/client";

  let { segments }: { segments: TimelineSegment[] } = $props();

  // CSS class per reason — the dashboard's existing badge palette already
  // covers these colours so we reuse it instead of inventing one. A
  // completed run reports its outcome (ran-ok / ran-failed) instead of the
  // live "running" chip so a reader does not mistake a finished run for an
  // in-flight one (issue #514).
  function reasonClass(reason: TimelineSegment["reason"]): string {
    switch (reason) {
      case "waiting-for-decision":
        return "badge amber";
      case "waiting-for-ci":
        return "badge accent";
      case "waiting-for-agent":
        return "badge muted";
      case "agent-ran-ok":
        return "badge green";
      case "agent-ran-failed":
        return "badge red";
      case "agent-ran-rate-limited":
        return "badge amber";
      case "agent-running":
        return "badge accent";
      default:
        return "badge";
    }
  }

  // Every idle reason leads with 💤 so a reader can tell at a glance which
  // rows are passive (the issue is parked, somebody else has to move) versus
  // active (an agent run is in flight). Only agent-running keeps an action
  // glyph. Kept in sync with renderWaitReason in internal/loop/timeline_render.go.
  function reasonLabel(reason: TimelineSegment["reason"]): string {
    switch (reason) {
      case "waiting-for-decision":
        return "💤 waiting for human";
      case "waiting-for-ci":
        return "💤 waiting for CI";
      case "waiting-for-agent":
        return "🤖 agent";
      case "agent-ran-ok":
        return "✅ agent ran";
      case "agent-ran-failed":
        return "❌ agent failed";
      case "agent-ran-rate-limited":
        return "⏳ rate-limited";
      case "agent-running":
        return "▶️ agent working";
      default:
        return reason;
    }
  }

  function eventLabel(e: TimelineSegment["fromEvent"]): string {
    switch (e.kind) {
      case "label-added":
        return e.label ? `label \`${e.label}\` set` : "issue opened";
      case "label-removed":
        return e.label ? `label \`${e.label}\` cleared` : "label removed";
      case "run-start":
        return "agent run started";
      case "run-end":
        if (e.success) return "agent run succeeded";
        return e.rateLimited ? "agent run rate-limited" : "agent run failed";
      case "issue-closed":
        return "issue closed";
      default:
        return e.kind;
    }
  }

  function formatDuration(secs: number): string {
    if (secs < 60) return `${secs}s`;
    if (secs < 3600) {
      const m = Math.floor(secs / 60);
      const s = secs % 60;
      return s === 0 ? `${m}m` : `${m}m${s}s`;
    }
    const h = Math.floor(secs / 3600);
    const m = Math.floor((secs % 3600) / 60);
    return m === 0 ? `${h}h` : `${h}h${m}m`;
  }

  function formatWhen(at: string): string {
    // The API ships ISO-8601 strings already in UTC, so a literal slice is
    // enough. Going through new Date() would re-normalise into the viewer's
    // locale and de-sync with the on-issue managed block. The year and seconds
    // are dropped to match formatTimelineWhen in
    // internal/loop/timeline_render.go (issue #1051): "2026-07-19T03:05:31Z"
    // becomes "07-19 03:05".
    return at.slice(5, 16).replace("T", " ");
  }
</script>

<details class="timeline">
  <summary>⏱ Timeline ({segments.length} step{segments.length === 1 ? "" : "s"})</summary>
  {#if segments.length === 0}
    <p class="muted">No history recorded yet.</p>
  {:else}
    <table>
      <thead>
        <tr>
          <th>When (UTC)</th>
          <th>Event</th>
          <th>Duration</th>
          <th>Waiting on</th>
        </tr>
      </thead>
      <tbody>
        {#each segments as seg (seg.from + ':' + seg.fromEvent.kind)}
          <tr>
            <td class="muted">{formatWhen(seg.from)}</td>
            <td>{eventLabel(seg.fromEvent)}</td>
            <td>{formatDuration(seg.durationSeconds)}</td>
            <td><span class={reasonClass(seg.reason)}>{reasonLabel(seg.reason)}</span></td>
          </tr>
        {/each}
      </tbody>
    </table>
  {/if}
</details>

<style>
  .timeline {
    margin-top: 1rem;
  }
  .timeline > summary {
    cursor: pointer;
    font-weight: 600;
  }
  .timeline table {
    width: 100%;
    margin-top: 0.5rem;
  }
</style>
