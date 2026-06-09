Plan determined — placing the note inside the existing "Label state machine" section is the most natural home, since that's where InputLabel selection is explained.

## Goal

Add a short, single-paragraph note to `README.md` warning users that there is a several-minute delay between adding a `loop/*` input label and the agent starting, due to GitHub's labelled-issue Search API index lag.

## Scope

Docs-only. No code, no config, no tests. One paragraph in `README.md`.

## Concrete change

**File:** `README.md`

**Location:** Inside the `# Label state machine` section (starts at line 590), immediately after the paragraph at lines 611–612 that explains the re-run trigger ("Re-run: to run an issue again, an allowlisted user moves it back to the InputLabel…") and before line 614 ("These label names are the recommended default…").

This is the right home because:
- The section already explains how labels select issues, which is exactly where a user wonders "why hasn't anything happened?"
- It sits before the worked `plan`/`code` example (line 616), so a reader following the example sees the caveat first.
- There is no existing "Troubleshooting" section; the user's issue offered that as one option, but inlining it here keeps the docs structure flat (no new top-level heading) and puts the note where the question naturally arises.

**Exact text to insert (new paragraph, blank lines above and below):**

> **Expect a few minutes of lag before the agent starts.** agentloop discovers labelled issues through the forge's labelled-issue search (on GitHub, the Search API), whose index updates with a delay — a fresh `loop/*` label has been observed to take ~10–12 minutes to become visible. This is normal; watch for the InProcessLabel (e.g. `loop/<prompt>-in-process`) to appear on the issue once the agent starts. Webhooks (see "Webhooks: skip the wait between ticks") do not bypass this — the search index is still the source of truth at tick time.

The wording stays close to the user-supplied note but:
- Says **forge**'s search rather than naming only GitHub, then parenthesises GitHub since agentloop is multi-forge (lines 141, 720 use the same convention).
- Adds the observed ~10–12 minute figure from the issue body, so users know what "a few minutes" means in practice.
- Cross-references the existing Webhooks section (line 996) to head off the next obvious question ("does the webhook fix this?"). Confirm during implementation by skimming `webhook.go` that webhooks don't sidestep the search; if they do, drop that sentence rather than make a false claim.

## Verification

- Render the README locally (or open the PR's "Files changed" tab) to confirm the paragraph lands between the re-run paragraph and the "These label names are the recommended default" line, with correct blank-line spacing.
- Confirm no broken link or formatting in the surrounding section.

## Non-goals

- No new heading, no Troubleshooting section, no FAQ.
- No mention of any specific workaround (polling interval, manual re-trigger) beyond pointing at the existing Webhooks docs — the issue explicitly asks for a single short paragraph.
- No code change to shorten the delay (would require switching off the Search API, out of scope).
