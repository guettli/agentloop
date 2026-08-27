-- configdb schema v6: persist Prompt.ReportIssue (repo-check prompt). The
-- column was missing, so a DB-backed repo would load the built-in repo-check
-- prompt with ReportIssue=false and the loop would comment on the triggering
-- issue instead of filing the readiness report as a new issue. Existing rows
-- default to 0 (comment/update behaviour, the pre-repo-check default); the
-- startup re-seed inserts the repo-check built-in with report_issue=1.

ALTER TABLE prompt ADD COLUMN report_issue INTEGER NOT NULL DEFAULT 0;
