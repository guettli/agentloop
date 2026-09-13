<script lang="ts">
  import { api, type RunDetail, type TranscriptEntry } from "../lib/api/client";
  import { links } from "../lib/router";
  import { renderMarkdown } from "../lib/markdown";

  let { loop, number, run }: { loop: string; number: number; run: string } = $props();

  let detail = $state<RunDetail | null>(null);
  let error = $state<string | null>(null);

  async function load() {
    try {
      detail = await api.getRun(loop, number, run);
      error = null;
    } catch (e) {
      error = e instanceof Error ? e.message : String(e);
    }
  }

  $effect(() => {
    void loop;
    void number;
    void run;
    load();
  });

  function entryLabel(kind: TranscriptEntry["kind"]): string {
    switch (kind) {
      case "agent_message":
        return "agent";
      case "agent_thought":
        return "thought";
      case "user_message":
        return "user";
      case "tool_call":
        return "tool";
      case "error":
        return "error";
      case "result":
        return "result";
      default:
        return kind;
    }
  }

  function entryBadgeClass(kind: TranscriptEntry["kind"]): string {
    switch (kind) {
      case "agent_message":
      case "user_message":
        return "badge accent";
      case "agent_thought":
        return "badge grey";
      case "tool_call":
        return "badge amber";
      case "error":
        return "badge red";
      case "result":
        return "badge green";
      default:
        return "badge";
    }
  }
</script>

<div class="crumbs">
  <a href={links.dashboard()}>Dashboard</a> /
  <a href={links.loop(loop)}>{loop}</a> /
  <a href={links.issue(loop, number)}>#{number}</a> /
  {run}
</div>

{#if error}<p class="error">{error}</p>{/if}

{#if detail}
  {@const r = detail}
  {@const sf = r.startFailure}
  {@const emptyRun = !r.result && r.transcript.entries.length === 0}
  <div class="row" style="justify-content:space-between;align-items:flex-start">
    <h2 style="margin:0">{r.name}</h2>
    <div class="row" style="gap:0.5rem">
      {#if r.result?.success}
        <span class="badge green">success</span>
      {:else if r.result}
        <span class="badge red">{r.result.errorKind || "failed"}</span>
      {:else if sf}
        <span class="badge red">{sf.reason || "no-result"}</span>
      {/if}
    </div>
  </div>

  {#if sf}
    <div class="card" style="margin-top:1rem;border-left:4px solid var(--danger,#c33)">
      <h3 style="margin-top:0">Failure reason</h3>
      <div class="muted">Reason: {sf.reason || "—"}</div>
      {#if sf.message}
        <div class="muted">Message: {sf.message}</div>
      {/if}
      <div class="muted">
        Kind: {sf.kind || "—"} · Agent started: {sf.agentStarted ? "yes" : "no"} · Timeout: {sf.timeout ? "yes" : "no"}
      </div>
      {#if emptyRun}
        <p class="muted" style="margin-top:0.5rem">
          This run produced no parseable output. See the reason above, the captured
          stderr, the worker log and the worker events below to distinguish an
          infrastructure abort (image pull failure, mount failure, OOM) from a
          mid-flight timeout or a leader-side setup failure.
        </p>
      {/if}
    </div>
  {/if}

  <div class="card" style="margin-top:1rem">
    <h3>Run</h3>
    <div class="muted">Started: {new Date(r.start).toLocaleString()}</div>
    <div class="muted">Repo: {r.loopName} · Issue: #{r.issueNum}</div>
    {#if r.agent}
      <div class="muted">
        Tool: {r.agent}{#if r.vendor && r.vendor.toLowerCase() !== r.agent.toLowerCase()} ({r.vendor}){/if}
      </div>
    {/if}
    {#if r.result?.model || r.requestedModel}
      <div class="muted">
        Model: {r.result?.model || r.requestedModel}
        {#if r.result?.model && r.requestedModel && r.requestedModel !== r.result.model}
          · requested {r.requestedModel}
        {/if}
      </div>
    {/if}
    {#if r.account}
      <div class="muted">Account: {r.account}</div>
    {/if}
    {#if r.result}
      <div class="muted">Stop reason: {r.result.stopReason || "—"}</div>
      {#if r.result.errorMessage}
        <div class="muted">Error: {r.result.errorMessage}</div>
      {/if}
      {#if r.result.route}
        <div class="muted">Route: {r.result.route}</div>
      {/if}
      <div class="muted">
        Tokens: input {r.result.inputTokens} · output {r.result.outputTokens}
        {#if r.result.cachedReadTokens || r.result.cachedWriteTokens || r.result.totalTokens}
          · cache read {r.result.cachedReadTokens}
          · cache write {r.result.cachedWriteTokens}
          · total {r.result.totalTokens}
        {/if}
      </div>
      {#if r.result.contextUsed || r.result.contextSize}
        <div class="muted">
          Context: {r.result.contextUsed} / {r.result.contextSize}
        </div>
      {/if}
      {#if r.result.costUSD}
        <div class="muted">
          Cost: ${r.result.costUSD.toFixed(4)}
        </div>
      {/if}
    {/if}
  </div>

  {@const hasAnyLog = !!(r.stderrTail || r.podLogTail || r.podEventsTail)}
  <div class="card" style="margin-top:1rem">
    <div class="row" style="justify-content:space-between;align-items:baseline">
      <h3 style="margin:0">Logs</h3>
      {#if hasAnyLog}
        <a href={links.runLogs(loop, number, run)}>Open logs page →</a>
      {/if}
    </div>
    <p class="muted" style="margin-top:0.4rem;margin-bottom:0">
      Stderr, worker Pod log and Pod events for this run — captured on every
      terminal transition (success and failure).
    </p>
    {#if !hasAnyLog}
      <p class="muted" style="margin-top:0.5rem">
        No worker logs were captured for this run.
      </p>
    {/if}
  </div>

  {#if r.stderrTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Stderr</h3>
        <a
          href={api.runFileURL(loop, number, run, "stderr")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.stderrTruncated}
          Showing the last chunk of the worker's captured stderr.
        {:else}
          Worker's captured stderr.
        {/if}
      </p>
      <pre class="pre">{r.stderrTail}</pre>
    </div>
  {/if}

  {#if r.podLogTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Worker log</h3>
        <a
          href={api.runFileURL(loop, number, run, "worker-pod.log")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.podLogTruncated}
          Showing the last chunk of the worker's log.
        {:else}
          Worker's stdout+stderr, captured by the dispatcher.
        {/if}
      </p>
      <pre class="pre">{r.podLogTail}</pre>
    </div>
  {/if}

  {#if r.podEventsTail}
    <div class="card" style="margin-top:1rem">
      <div class="row" style="justify-content:space-between;align-items:baseline">
        <h3 style="margin:0">Worker events</h3>
        <a
          href={api.runFileURL(loop, number, run, "worker-pod-events.txt")}
          target="_blank"
          rel="noopener"
        >
          Download raw
        </a>
      </div>
      <p class="muted" style="margin-top:0.4rem">
        {#if r.podEventsTruncated}
          Showing the last chunk of worker events.
        {:else}
          Infrastructure events recovered alongside the worker log.
        {/if}
      </p>
      <pre class="pre">{r.podEventsTail}</pre>
    </div>
  {/if}

  {#if r.hasOutput || r.hasPrompt || r.hasStderr || r.hasPodLog || r.hasPodEvents || sf}
    <div class="card" style="margin-top:1rem">
      <h3>Files</h3>
      <div class="actions">
        {#if r.hasPrompt}
          <a
            href={api.runFileURL(loop, number, run, "prompt.md")}
            target="_blank"
            rel="noopener"
          >
            prompt.md
          </a>
        {/if}
        {#if r.hasOutput}
          <a
            href={api.runFileURL(loop, number, run, "output.json")}
            target="_blank"
            rel="noopener"
          >
            output.json
          </a>
        {/if}
        {#if r.hasStderr}
          <a
            href={api.runFileURL(loop, number, run, "stderr")}
            target="_blank"
            rel="noopener"
          >
            stderr
          </a>
        {/if}
        {#if r.hasPodLog}
          <a
            href={api.runFileURL(loop, number, run, "worker-pod.log")}
            target="_blank"
            rel="noopener"
          >
            worker-pod.log
          </a>
        {/if}
        {#if r.hasPodEvents}
          <a
            href={api.runFileURL(loop, number, run, "worker-pod-events.txt")}
            target="_blank"
            rel="noopener"
          >
            worker-pod-events.txt
          </a>
        {/if}
        {#if sf}
          <a
            href={api.runFileURL(loop, number, run, "start-failure.json")}
            target="_blank"
            rel="noopener"
          >
            start-failure.json
          </a>
        {/if}
      </div>
    </div>
  {/if}

  <div class="card" style="margin-top:1rem">
    <h3>Transcript</h3>
    {#if r.transcript.entries.length === 0}
      <p class="muted">Transcript is empty.</p>
    {:else}
      {#each r.transcript.entries as e, i (i)}
        <div class="card" style="margin-top:0.5rem;background:var(--panel-2)">
          <div class="row" style="gap:0.5rem;margin-bottom:0.4rem">
            <span class={entryBadgeClass(e.kind)}>{entryLabel(e.kind)}</span>
            {#if e.tool}<span class="muted">{e.tool}</span>{/if}
            {#if e.title}<span class="muted">— {e.title}</span>{/if}
            {#if e.status}<span class="muted">[{e.status}]</span>{/if}
          </div>
          {#if e.kind === "tool_call"}
            {#if e.input}
              <details>
                <summary class="muted">input</summary>
                <pre class="pre">{e.input}</pre>
              </details>
            {/if}
            {#if e.output}
              <details>
                <summary class="muted">output</summary>
                <pre class="pre">{e.output}</pre>
              </details>
            {/if}
            {#if e.text}
              <div class="md">{@html renderMarkdown(e.text)}</div>
            {/if}
          {:else if e.kind === "error"}
            <pre class="pre">{e.text}</pre>
          {:else if e.text}
            <div class="md">{@html renderMarkdown(e.text)}</div>
          {/if}
        </div>
      {/each}
    {/if}
    {#if r.transcript.truncated}
      <p class="muted">Transcript truncated after {r.transcript.bytesRead} bytes.</p>
    {/if}
  </div>
{/if}
