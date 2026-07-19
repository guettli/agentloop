// Extract the `## Questions` block that the planning agent may emit at the top
// of an issue body (see internal/config/defaults/plan.md). The block is a
// numbered list — one question per item — that the user needs to answer in a
// comment before the plan can settle. Pulling the questions out lets the UI
// render each one with its own input field so the user does not have to scroll
// between the question and the feedback textarea.

export interface ExtractedQuestions {
  // One entry per numbered item, with inline markdown preserved. Multi-line
  // items are joined with a single space so a wrapped question stays as one
  // string.
  questions: string[];
  // The original body with the `## Questions` heading and its numbered list
  // removed, so the issue-body card does not repeat what the form already
  // shows.
  bodyWithoutQuestions: string;
}

// Matches the `## Questions` heading exactly. Case-sensitive to line up with
// the planning-prompt contract in internal/config/defaults/plan.md.
const headingRe = /^##\s+Questions\s*$/;
// Any level-1 or level-2 heading terminates the block.
const nextHeadingRe = /^#{1,2}\s/;
const numberedRe = /^\s*(\d+)\.\s+(.*)$/;
// Recognise the <details>/<summary> wrapper the loop applies to the
// "## Questions" section in the forge-rendered body (see wrapPlanQuestions
// in internal/loop/plan.go) so we can strip the whole block — otherwise the
// orphaned tags would show up as escaped text in the issue-body card.
const detailsOpenRe = /^\s*<details(\s|>|$)/i;
const summaryLineRe = /^\s*<\/?summary(\s|>|$)/i;

// Canonicalise a question string so trivial formatting differences (extra
// whitespace, wrapping) between plan revisions don't defeat the "already
// answered" lookup in the IssueDetail view. Trim + collapse internal runs of
// whitespace; keep case and punctuation so the match stays predictable.
export function normaliseQuestion(q: string): string {
  return q.trim().replace(/\s+/g, " ");
}

export function extractQuestions(body: string): ExtractedQuestions {
  if (!body) return { questions: [], bodyWithoutQuestions: body };
  const lines = body.split("\n");
  let start = -1;
  for (let i = 0; i < lines.length; i++) {
    if (headingRe.test(lines[i])) {
      start = i;
      break;
    }
  }
  if (start === -1) return { questions: [], bodyWithoutQuestions: body };

  let end = lines.length;
  for (let i = start + 1; i < lines.length; i++) {
    if (nextHeadingRe.test(lines[i])) {
      end = i;
      break;
    }
  }

  const questions: string[] = [];
  for (let i = start + 1; i < end; i++) {
    const line = lines[i];
    const m = numberedRe.exec(line);
    if (m) {
      questions.push(m[2].trim());
      continue;
    }
    // Continuation of the previous item: an indented, non-blank line that is
    // not itself a numbered entry. Keeps a wrapped question as one string.
    if (questions.length > 0 && line.trim() !== "" && /^\s/.test(line)) {
      questions[questions.length - 1] =
        (questions[questions.length - 1] + " " + line.trim()).trim();
    }
  }

  if (questions.length === 0) return { questions: [], bodyWithoutQuestions: body };

  // If the heading is wrapped in a <details>/<summary> block (the loop does
  // this on the forge side — see wrapPlanQuestions in
  // internal/loop/plan.go), extend the strip range backwards so the opener
  // and its summary line do not survive as orphan tags. The closing
  // </details> already sits inside [start, end) — the next H1/H2 heading
  // that terminates the block sits below it — so no forward extension is
  // needed.
  let stripStart = start;
  for (let i = start - 1; i >= 0; i--) {
    const t = lines[i].trim();
    if (t === "" || summaryLineRe.test(lines[i])) continue;
    if (detailsOpenRe.test(lines[i])) stripStart = i;
    break;
  }

  // Strip the whole block (wrapper + heading + list) and collapse any
  // resulting run of blank lines so the body reads cleanly.
  const before = lines.slice(0, stripStart);
  const after = lines.slice(end);
  const stripped = [...before, ...after].join("\n").replace(/\n{3,}/g, "\n\n");
  return { questions, bodyWithoutQuestions: stripped.trim() };
}
