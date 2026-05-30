# Open questions during implementation

## 1. Prompt labels: derive defaults, or require all three explicitly?

README "Label state machine" says the `-in-progress` / `-done` suffixes are the *recommended*
pattern and the three label names are "configurable per prompt" — implying derive-by-default.
AGENTS.md says "Avoid fallbacks. Fail if something is missing."

These pull in opposite directions for the prompt front-matter:
- (A) Require only `inputLabel`; derive `processingLabel = inputLabel + "-in-progress"` and
  `outputLabel = inputLabel + "-done"` when omitted. (Matches README, convenient.)
- (B) Require all three explicitly; error if any is missing. (Matches AGENTS "no fallbacks".)

**Proceeding with (A)** for now (derive when omitted, allow override). Easy to switch to (B) — say
the word and I'll make all three required.

> A:

## 2. Where does the forge API token come from?

forge needs an API token to create labels, move labels and post comments. The README/config
do not say where it comes from. Storing tokens in config.yaml (committed) would be unsafe.

**Proceeding with** an environment variable `AGENTLOOP_FORGE_TOKEN`, read once per agentloop
invocation and passed to the forge client. Open points:
- One token per invocation vs per-repo/per-domain tokens (if you run loops across multiple
  forges needing different tokens).
- Env var name.

> A:
