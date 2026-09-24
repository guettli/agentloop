-- configdb schema v14: per-prompt acpx tool override (issue #1373).
--
-- `tool` names an entry in the repo's acpx-config `tools:` list whose
-- overrides apply to every run of THIS prompt, regardless of the labels on
-- the issue. The pre-existing tool mechanism selects by issue label, which
-- cannot express "code on Claude, review on Gemini": one issue carries the
-- same labels through plan, code and review, so a label-selected tool routes
-- every phase to the same agent.
--
-- Empty (the default for every existing row) keeps today's behaviour: the run
-- uses the base acpx-config, or whatever tool the issue's own label selects.
-- So upgrading an existing store is a no-op and an operator opts a prompt in.

-- `reviews_pr` marks a prompt whose subject is the issue's code PR rather than
-- the issue itself: its run gets the PR + branch injected into the prompt (the
-- per-issue clone is reset to the base branch on every start, so without it the
-- agent would review the wrong tree) and its final message is posted on the PR.
ALTER TABLE prompt ADD COLUMN tool TEXT NOT NULL DEFAULT '';
ALTER TABLE prompt ADD COLUMN reviews_pr INTEGER NOT NULL DEFAULT 0;
