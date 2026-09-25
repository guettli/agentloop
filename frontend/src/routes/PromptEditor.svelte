<script lang="ts">
  import { untrack } from "svelte";
  import {
    api,
    ApiError,
    type PromptView,
    type PromptUpdate,
  } from "../lib/api/client";

  // PromptEditor is a modal-style form the RepoDetail "Prompts" tab opens for
  // both create and edit. The parent owns the open/close state and reloads the
  // list when the editor reports a save so the caller sees the fresh row.
  let {
    repo,
    prompt,
    onsaved,
    oncancel,
  }: {
    repo: string;
    prompt: PromptView;
    onsaved: (updated: PromptView) => void;
    oncancel: () => void;
  } = $props();

  // Form state seeded from the incoming prompt. The reads are inside untrack()
  // so we do not tie the initial-value capture to prompt's reactivity — the
  // parent unmounts+remounts this modal per open, which is the seed point we
  // actually want; a later prop mutation without unmount would otherwise be
  // flagged by svelte-check as `state_referenced_locally`.
  let inputLabel = $state(untrack(() => prompt.inputLabel));
  let inProcessLabel = $state(untrack(() => prompt.inProcessLabel));
  let outputLabel = $state(untrack(() => prompt.outputLabel));
  let questionsLabel = $state(untrack(() => prompt.questionsLabel));
  let openOnly = $state(untrack(() => prompt.openOnly));
  let concurrency = $state(untrack(() => prompt.concurrency));
  let timeoutSeconds = $state(untrack(() => prompt.timeoutSeconds));
  let maxRestarts = $state(untrack(() => prompt.maxRestarts));
  let maxInfraRetries = $state(untrack(() => prompt.maxInfraRetries));
  let maxTimeouts = $state(untrack(() => prompt.maxTimeouts));
  let ciGateLabel = $state(untrack(() => prompt.ciGateLabel));
  let maxCIFixes = $state(untrack(() => prompt.maxCIFixes));
  let ciPendingTimeoutSeconds = $state(untrack(() => prompt.ciPendingTimeoutSeconds));
  let maxIssueUpdates = $state(untrack(() => prompt.maxIssueUpdates));
  let maxPRFeedback = $state(untrack(() => prompt.maxPRFeedback));
  let ciPassLabel = $state(untrack(() => prompt.ciPassLabel));
  let autoMergeLabel = $state(untrack(() => prompt.autoMergeLabel));
  let waitingForReviewLabel = $state(untrack(() => prompt.waitingForReviewLabel));
  let mergeMethod = $state<"squash" | "merge" | "rebase">(untrack(() => prompt.mergeMethod));
  let maxConflictFixes = $state(untrack(() => prompt.maxConflictFixes));
  let mergeFixConcurrency = $state(untrack(() => prompt.mergeFixConcurrency));
  let maxUnknownMergeabilityPolls = $state(untrack(() => prompt.maxUnknownMergeabilityPolls));
  let updateIssueBody = $state(untrack(() => prompt.updateIssueBody));
  let pendingInfraTimeoutSeconds = $state(untrack(() => prompt.pendingInfraTimeoutSeconds));
  let maxOOMRetries = $state(untrack(() => prompt.maxOOMRetries));
  let parkingLabels = $state(untrack(() => (prompt.parkingLabels ?? []).join(", ")));
  let reportIssue = $state(untrack(() => prompt.reportIssue));
  let reviewsPR = $state(untrack(() => prompt.reviewsPR));
  let maxReviewCycles = $state(untrack(() => prompt.maxReviewCycles));
  let tool = $state(untrack(() => prompt.tool));
  let body = $state(untrack(() => prompt.body));
  // Routes are round-tripped as newline-separated `token = label` lines so the
  // whole map fits in one <textarea>. Splitting on save keeps the API contract
  // (map<string,string>) and rejects lines missing an `=` inline.
  let routesText = $state(untrack(() => routesToText(prompt.routes ?? {})));

  let saveError = $state<string | null>(null);
  let busy = $state(false);

  function routesToText(m: Record<string, string>): string {
    return Object.entries(m)
      .map(([k, v]) => `${k} = ${v}`)
      .join("\n");
  }

  function textToRoutes(t: string): Record<string, string> | string {
    const out: Record<string, string> = {};
    for (const raw of t.split("\n")) {
      const line = raw.trim();
      if (line === "") continue;
      const eq = line.indexOf("=");
      if (eq < 0) return `Route line missing "=": ${line}`;
      const k = line.slice(0, eq).trim();
      const v = line.slice(eq + 1).trim();
      if (k === "") return `Route line has empty token: ${line}`;
      out[k] = v;
    }
    return out;
  }

  async function onSubmit(e: Event) {
    e.preventDefault();
    saveError = null;
    const routes = textToRoutes(routesText);
    if (typeof routes === "string") {
      saveError = routes;
      return;
    }
    const update: PromptUpdate = {
      inputLabel,
      inProcessLabel,
      outputLabel,
      questionsLabel,
      openOnly,
      concurrency: Number(concurrency) || 0,
      timeoutSeconds: Number(timeoutSeconds) || 0,
      maxRestarts: Number(maxRestarts) || 0,
      maxInfraRetries: Number(maxInfraRetries) || 0,
      maxTimeouts: Number(maxTimeouts) || 0,
      ciGateLabel,
      maxCIFixes: Number(maxCIFixes) || 0,
      ciPendingTimeoutSeconds: Number(ciPendingTimeoutSeconds) || 0,
      maxIssueUpdates: Number(maxIssueUpdates) || 0,
      maxPRFeedback: Number(maxPRFeedback) || 0,
      ciPassLabel,
      autoMergeLabel,
      waitingForReviewLabel,
      mergeMethod,
      maxConflictFixes: Number(maxConflictFixes) || 0,
      mergeFixConcurrency: Number(mergeFixConcurrency) || 0,
      maxUnknownMergeabilityPolls: Number(maxUnknownMergeabilityPolls) || 0,
      updateIssueBody,
      pendingInfraTimeoutSeconds: Number(pendingInfraTimeoutSeconds) || 0,
      maxOOMRetries: Number(maxOOMRetries) || 0,
      parkingLabels: parkingLabels
        .split(",")
        .map((s) => s.trim())
        .filter((s) => s.length > 0),
      reportIssue,
      reviewsPR,
      maxReviewCycles: Number(maxReviewCycles) || 0,
      tool,
      routes,
      body,
    };
    busy = true;
    try {
      const updated = await api.updateRepoPrompt(repo, prompt.name, update);
      onsaved(updated);
    } catch (err) {
      saveError = err instanceof ApiError ? err.message : err instanceof Error ? err.message : String(err);
    } finally {
      busy = false;
    }
  }
</script>

<div class="modal-backdrop" role="dialog" aria-modal="true" aria-label={`Edit prompt ${prompt.name}`}>
  <form class="modal prompt-modal" onsubmit={onSubmit}>
    <h3 style="margin-top:0">
      Edit prompt <code>{prompt.name}</code>
      {#if prompt.builtin}
        <span class="badge grey" style="margin-left:0.5rem">built-in</span>
      {:else}
        <span class="badge accent" style="margin-left:0.5rem">override</span>
      {/if}
    </h3>
    <p class="muted" style="margin:0 0 0.75rem;word-break:break-all">
      <code>{prompt.path}</code>
    </p>

    <div class="grid2">
      <label class="field">
        <span>Input label</span>
        <input bind:value={inputLabel} placeholder="loop/plan" />
      </label>
      <label class="field">
        <span>In-process label</span>
        <input bind:value={inProcessLabel} placeholder="loop/plan-in-process" />
      </label>
      <label class="field">
        <span>Output label</span>
        <input bind:value={outputLabel} placeholder="loop/plan-done" />
      </label>
      <label class="field">
        <span>Questions label <span class="muted">(alternate output when the plan still has open questions; empty disables)</span></span>
        <input bind:value={questionsLabel} placeholder="loop/plan-questions" />
      </label>
      <label class="field row" style="align-items:center;gap:0.5rem">
        <input type="checkbox" style="width:auto" bind:checked={openOnly} />
        <span style="display:inline;margin:0">Open only <span class="muted">(skip closed issues)</span></span>
      </label>
    </div>

    <div class="grid2">
      <label class="field">
        <span>Concurrency</span>
        <input type="number" min="0" bind:value={concurrency} />
      </label>
      <label class="field">
        <span>Timeout (seconds)</span>
        <input type="number" min="0" bind:value={timeoutSeconds} />
      </label>
      <label class="field">
        <span>Max restarts</span>
        <input type="number" min="0" bind:value={maxRestarts} />
      </label>
      <label class="field">
        <span>Max infra retries</span>
        <input type="number" min="0" bind:value={maxInfraRetries} />
      </label>
      <label class="field">
        <span>Max timeouts</span>
        <input type="number" min="0" bind:value={maxTimeouts} />
      </label>
      <label class="field">
        <span>Max issue updates</span>
        <input type="number" min="0" bind:value={maxIssueUpdates} />
      </label>
      <label class="field">
        <span>Max PR feedback</span>
        <input type="number" min="0" bind:value={maxPRFeedback} />
      </label>
    </div>

    <div class="grid2">
      <label class="field">
        <span>CI gate label <span class="muted">(empty disables CI gating)</span></span>
        <input bind:value={ciGateLabel} placeholder="loop/code-ci-pending" />
      </label>
      <label class="field">
        <span>CI pass label</span>
        <input bind:value={ciPassLabel} placeholder="loop/code-done" />
      </label>
      <label class="field">
        <span>Max CI fixes</span>
        <input type="number" min="0" bind:value={maxCIFixes} />
      </label>
      <label class="field">
        <span>CI pending timeout (seconds)</span>
        <input type="number" min="0" bind:value={ciPendingTimeoutSeconds} />
      </label>
    </div>

    <div class="grid2">
      <label class="field">
        <span>Auto-merge label</span>
        <input bind:value={autoMergeLabel} placeholder="automerge" />
      </label>
      <label class="field">
        <span>Waiting-for-review label</span>
        <input bind:value={waitingForReviewLabel} placeholder="loop/waiting-for-review" />
      </label>
      <label class="field">
        <span>Merge method</span>
        <select bind:value={mergeMethod}>
          <option value="squash">squash</option>
          <option value="merge">merge</option>
          <option value="rebase">rebase</option>
        </select>
      </label>
      <label class="field">
        <span>Max conflict fixes</span>
        <input type="number" min="0" bind:value={maxConflictFixes} />
      </label>
      <label class="field">
        <span>Merge-fix concurrency</span>
        <input type="number" min="0" bind:value={mergeFixConcurrency} />
      </label>
      <label class="field">
        <span>Max unknown-mergeability polls</span>
        <input type="number" min="0" bind:value={maxUnknownMergeabilityPolls} />
      </label>
      <label class="field row" style="align-items:center;gap:0.5rem">
        <input type="checkbox" style="width:auto" bind:checked={updateIssueBody} />
        <span style="display:inline;margin:0">Update issue body <span class="muted">(let the agent rewrite the issue description)</span></span>
      </label>
    </div>

    <div class="grid2">
      <label class="field">
        <span>Agent tool <span class="muted">(name from this repo's acpx-config <code>tools:</code>; empty = base agent)</span></span>
        <input bind:value={tool} placeholder="gemini" />
      </label>
      <label class="field">
        <span>Parking labels <span class="muted">(comma separated, non-<code>loop/</code>)</span></span>
        <input bind:value={parkingLabels} placeholder="later" />
      </label>
      <label class="field">
        <span>Pending-infra timeout (seconds)</span>
        <input type="number" min="0" bind:value={pendingInfraTimeoutSeconds} />
      </label>
      <label class="field">
        <span>Max OOM retries</span>
        <input type="number" min="0" bind:value={maxOOMRetries} />
      </label>
      <label class="field">
        <span>Max review cycles <span class="muted">(hand-backs before escalating; 0 = never hand back)</span></span>
        <input type="number" min="0" bind:value={maxReviewCycles} />
      </label>
      <label class="field row" style="align-items:center;gap:0.5rem">
        <input type="checkbox" style="width:auto" bind:checked={reviewsPR} />
        <span style="display:inline;margin:0">Reviews the PR <span class="muted">(run against the issue's code PR; the result is posted there)</span></span>
      </label>
      <label class="field row" style="align-items:center;gap:0.5rem">
        <input type="checkbox" style="width:auto" bind:checked={reportIssue} />
        <span style="display:inline;margin:0">Report issue <span class="muted">(file the result as a new issue)</span></span>
      </label>
    </div>

    <label class="field">
      <span>Routes <span class="muted">(one <code>token = loop/label</code> per line; the agent emits the token in a trailing marker)</span></span>
      <textarea rows="3" bind:value={routesText} placeholder="need-more-context = loop/plan-blocked"></textarea>
    </label>

    <label class="field">
      <span>Body <span class="muted">(markdown; front-matter is set from the fields above)</span></span>
      <textarea class="mono" rows="18" bind:value={body}></textarea>
    </label>

    {#if saveError}<p class="error">{saveError}</p>{/if}

    <div class="actions">
      <button type="button" onclick={oncancel} disabled={busy}>Cancel</button>
      <button type="submit" class="primary" disabled={busy}>
        {busy ? "Saving…" : "Save prompt"}
      </button>
    </div>
  </form>
</div>

<style>
  .prompt-modal {
    max-width: 820px;
    max-height: 90vh;
    overflow-y: auto;
  }
  .grid2 {
    display: grid;
    gap: 0 1rem;
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .grid2 :global(label.field) {
    min-width: 0;
  }
  textarea.mono {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 0.85rem;
  }
</style>
