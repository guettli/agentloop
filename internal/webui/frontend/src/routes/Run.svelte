<script lang="ts">
  import { onMount } from "svelte";
  import Layout from "../lib/Layout.svelte";
  import RelativeTime from "../lib/RelativeTime.svelte";
  import { api, ApiError } from "../lib/api";
  import type { RunDetail, TranscriptEntry } from "../lib/api";
  import { setFlash } from "../lib/stores";

  // Run detail: transcript timeline + raw-file download links.
  // Mirrors the old run.html template; the heavy lifting (output.json
  // parsing) happens server-side, so this view stays straightforward.
  let { params = {} }: { params?: Record<string, string> } = $props();
  const loopName = $derived(params.loop ?? "");
  const issueNum = $derived(parseInt(params.issue ?? "0", 10));
  const runName = $derived(params.run ?? "");

  let detail = $state<RunDetail | null>(null);
  let loading = $state(true);
  let openIndex = $state<Record<number, boolean>>({});

  onMount(() => {
    (async () => {
      try {
        detail = await api.run(loopName, issueNum, runName);
      } catch (e) {
        if (!(e instanceof ApiError) || e.status !== 401) {
          setFlash(
            "danger",
            `Failed to load run: ${e instanceof Error ? e.message : String(e)}`,
          );
        }
      } finally {
        loading = false;
      }
    })();
  });

  function badgeFor(kind: TranscriptEntry["kind"]): string {
    switch (kind) {
      case "agent_message":
      case "user_message":
        return "primary";
      case "agent_thought":
        return "secondary";
      case "tool_call":
        return "info";
      case "result":
        return "success";
      case "error":
        return "danger";
    }
    return "secondary";
  }

  function labelFor(kind: TranscriptEntry["kind"]): string {
    switch (kind) {
      case "agent_message":
        return "agent";
      case "user_message":
        return "user";
      case "agent_thought":
        return "thought";
      case "tool_call":
        return "tool";
      case "result":
        return "result";
      case "error":
        return "error";
    }
    return kind;
  }

  function previewFor(e: TranscriptEntry): string {
    const raw =
      e.text ||
      e.input ||
      e.output ||
      e.title ||
      e.tool ||
      "";
    return raw.length > 120 ? raw.slice(0, 117) + "…" : raw;
  }

  function toggle(i: number) {
    openIndex[i] = !openIndex[i];
    openIndex = { ...openIndex };
  }
</script>

<Layout title="Run">
  <nav aria-label="breadcrumb">
    <ol class="breadcrumb">
      <li class="breadcrumb-item"><a href="#/">Dashboard</a></li>
      <li class="breadcrumb-item">
        <a href="#/loops/{loopName}">{loopName}</a>
      </li>
      <li class="breadcrumb-item">
        <a href="#/loops/{loopName}/issues/{issueNum}">Issue #{issueNum}</a>
      </li>
      <li class="breadcrumb-item active">{runName}</li>
    </ol>
  </nav>

  {#if loading}
    <p class="text-muted">Loading…</p>
  {/if}

  {#if detail}
    {@const d = detail}
    <h1 class="h3 mb-3">Run <code class="small">{d.name}</code></h1>

    <dl class="row mb-4">
      <dt class="col-sm-3">Started</dt>
      <dd class="col-sm-9"><RelativeTime value={d.start} /></dd>

      <dt class="col-sm-3">Status</dt>
      <dd class="col-sm-9">
        {#if d.result}
          {#if d.result.success}
            <span class="badge text-bg-success">success</span>
          {:else}
            <span class="badge text-bg-danger">incomplete</span>
          {/if}
          {#if d.result.stopReason}
            <span class="text-muted ms-2">{d.result.stopReason}</span>
          {/if}
        {:else}
          <span class="badge text-bg-secondary">no parseable result</span>
        {/if}
      </dd>

      {#if d.result}
        {#if d.result.errorMessage}
          <dt class="col-sm-3">Error</dt>
          <dd class="col-sm-9">
            <pre class="bg-light p-2 mb-0">{d.result.errorMessage}</pre>
          </dd>
        {/if}
        {#if d.result.route}
          <dt class="col-sm-3">Route</dt>
          <dd class="col-sm-9"><code>{d.result.route}</code></dd>
        {/if}
        {#if d.result.inputTokens || d.result.outputTokens}
          <dt class="col-sm-3">Tokens</dt>
          <dd class="col-sm-9">
            {d.result.inputTokens} in / {d.result.outputTokens} out
          </dd>
        {/if}
      {/if}

      <dt class="col-sm-3">Raw files</dt>
      <dd class="col-sm-9">
        {#if d.hasOutput}
          <a
            href={api.runFileURL(loopName, issueNum, runName, "output.json")}
            target="_blank"
            rel="noopener">output.json</a
          >
        {:else}
          <span class="text-muted">output.json (missing)</span>
        {/if}
        ·
        {#if d.hasPrompt}
          <a
            href={api.runFileURL(loopName, issueNum, runName, "prompt.txt")}
            target="_blank"
            rel="noopener">prompt.txt</a
          >
        {:else}
          <span class="text-muted">prompt.txt (missing)</span>
        {/if}
        ·
        {#if d.hasStderr}
          <a
            href={api.runFileURL(loopName, issueNum, runName, "stderr.log")}
            target="_blank"
            rel="noopener">stderr.log</a
          >
        {:else}
          <span class="text-muted">stderr.log (missing)</span>
        {/if}
      </dd>
    </dl>

    <h2 class="h4 mt-4">Transcript</h2>
    {#if d.transcript.truncated}
      <div class="alert alert-warning" role="status">
        <strong>Transcript truncated.</strong> Only the first
        {d.transcript.entries.length} entries are rendered.
        Open
        <a
          href={api.runFileURL(loopName, issueNum, runName, "output.json")}
          target="_blank"
          rel="noopener">output.json</a
        > to see the full stream.
      </div>
    {/if}

    {#if d.transcript.entries.length === 0}
      <p class="text-muted">
        No transcript entries yet. The run may still be in flight, or
        output.json is missing.
      </p>
    {:else}
      <div class="accordion mb-4">
        {#each d.transcript.entries as e, i (i)}
          {@const open = !!openIndex[i]}
          <div class="accordion-item">
            <h2 class="accordion-header">
              <button
                class="accordion-button {open ? '' : 'collapsed'}"
                type="button"
                aria-expanded={open}
                onclick={() => toggle(i)}
              >
                <span class="badge text-bg-{badgeFor(e.kind)} me-2"
                  >{labelFor(e.kind)}</span
                >
                {#if e.tool}<span class="me-2"><code>{e.tool}</code></span>{/if}
                {#if e.status}
                  <span class="me-2 text-muted small">{e.status}</span>
                {/if}
                <span class="text-truncate text-muted small"
                  >{previewFor(e)}</span
                >
              </button>
            </h2>
            {#if open}
              <div class="accordion-collapse collapse show">
                <div class="accordion-body">
                  {#if e.title}
                    <p class="mb-1">
                      <strong>Title:</strong> <code>{e.title}</code>
                    </p>
                  {/if}
                  {#if e.input}
                    <p class="mb-1"><strong>Input</strong></p>
                    <pre class="bg-light p-2">{e.input}</pre>
                  {/if}
                  {#if e.output}
                    <p class="mb-1"><strong>Output</strong></p>
                    <pre class="bg-light p-2">{e.output}</pre>
                  {/if}
                  {#if e.text}
                    <pre class="bg-light p-2 mb-0">{e.text}</pre>
                  {/if}
                </div>
              </div>
            {/if}
          </div>
        {/each}
      </div>
      <p class="text-muted small">
        Parsed {d.transcript.bytesRead} bytes · {d.transcript.entries.length}
        entries.
      </p>
    {/if}
  {/if}
</Layout>
