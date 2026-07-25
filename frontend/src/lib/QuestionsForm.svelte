<script lang="ts">
  // Renders the numbered questions the planning agent left in the issue body,
  // each with its own textarea, so the reviewer can answer inline instead of
  // scrolling back to a single free-form comment box. Answers are assembled
  // into one comment that echoes each question above its response, which is
  // robust if the plan renumbers the list on the next tick.

  import { escapeHtml, inline } from "./markdown";

  let {
    questions,
    disabled = false,
    onSubmit,
  }: {
    questions: string[];
    disabled?: boolean;
    // Receives the assembled comment, the subset of `questions` the user
    // actually filled in (so the caller can remember them and hide those
    // entries on the next re-plan — issue #922), and the follow-up `action`
    // the user picked so the caller can transition the loop label in the
    // same click (issue #959).
    onSubmit: (
      comment: string,
      answered: string[],
      action: "plan" | "code" | "code+automerge",
    ) => Promise<void>;
  } = $props();

  let answers = $state<string[]>([]);

  // Reset the input array when the question list changes (e.g. after a
  // re-plan). Copying `questions.length` into the effect keeps this decoupled
  // from any parent-side mutation of the same array reference.
  $effect(() => {
    if (answers.length !== questions.length) {
      answers = questions.map(() => "");
    }
  });

  let anyAnswered = $derived(answers.some((a) => a.trim() !== ""));

  function renderQuestion(q: string): string {
    return inline(escapeHtml(q));
  }

  function buildComment(): { text: string; answered: string[] } {
    const parts: string[] = [];
    const answered: string[] = [];
    for (let i = 0; i < questions.length; i++) {
      const ans = answers[i]?.trim();
      if (!ans) continue;
      answered.push(questions[i]);
      // Echo the question so the assembled comment is readable even if the
      // plan renumbers the list on the next tick.
      parts.push(`${i + 1}. ${questions[i]}`);
      // Quote the answer so multi-line responses stay attached to their
      // question when the comment is rendered by the forge.
      parts.push(
        ans
          .split("\n")
          .map((l) => `> ${l}`)
          .join("\n"),
      );
    }
    return { text: parts.join("\n\n"), answered };
  }

  async function submit(action: "plan" | "code" | "code+automerge") {
    const { text, answered } = buildComment();
    await onSubmit(text, answered, action);
    answers = questions.map(() => "");
  }
</script>

<div class="questions">
  {#each questions as q, i (i)}
    <div class="question">
      <div class="q-text">{i + 1}. {@html renderQuestion(q)}</div>
      <textarea
        rows="2"
        bind:value={answers[i]}
        placeholder="Your answer…"
        {disabled}
      ></textarea>
    </div>
  {/each}
  <div class="actions">
    <button
      class="primary"
      onclick={() => submit("plan")}
      disabled={disabled || !anyAnswered}
      title="Post answers and re-run the planning agent."
    >
      Plan again
    </button>
    <button
      class="primary"
      onclick={() => submit("code")}
      {disabled}
      title="Post answers (if any) and hand off to the coding agent."
    >
      Code
    </button>
    <button
      class="primary"
      onclick={() => submit("code+automerge")}
      {disabled}
      title="Post answers (if any), hand off to the coding agent, and merge the PR automatically once CI is green."
    >
      Code + automerge
    </button>
  </div>
</div>

<style>
  .question {
    margin-bottom: 0.9rem;
  }
  .q-text {
    margin-bottom: 0.3rem;
    overflow-wrap: anywhere;
  }
  .question textarea {
    min-height: 4rem;
  }
</style>
