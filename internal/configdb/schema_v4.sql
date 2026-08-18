-- configdb schema v4: persist Prompt.QuestionsLabel (issue #1029). The column
-- was missing, so the #904 loop/plan-questions vs loop/plan-done split could
-- never take effect for a DB-backed repo. Existing rows default to '' (no
-- questions label), which is the pre-#904 behaviour; the startup re-seed then
-- writes the real value back into every builtin=1 plan row.

ALTER TABLE prompt ADD COLUMN questions_label TEXT NOT NULL DEFAULT '';
