## Goal

Add a one-click jump from each issue row (and the issue detail page) to:
1. The source-of-truth GitHub issue (primary ask).
2. The associated plan PR and code PR, when they exist.

All forge links open in a new tab. The internal detail-page link (`/loop/.../issue/N`) stays — it just stops being the *only* way out.

## Approach

### 1. URL construction (`internal/webui/data.go`)

Add a small pure helper:

```go
// issueURL appends "/issues/N" to the configured repo URL.
// Trims a single trailing slash on repoURL; assumes the configured
// RepoURL is a forge HTML root (github.com/<owner>/<repo>), which is
// what config validation already enforces today.
func issueURL(repoURL string, n int) string
```

GitHub is the only forge in `internal/tracker` today, so a path-based concat is sufficient and matches `repoURL/issues/N`. No new dependency on `net/url` is needed; a `strings.TrimRight(repoURL, "/")` + `fmt.Sprintf` is enough. Document the GitHub assumption in a one-line comment; future forges can revisit.

### 2. Surface URLs on the view structs (`internal/webui/data.go`)

Extend `IssueView` so the template doesn't reconstruct URLs:

```go
type IssueView struct {
    ...
    IssueURL  string // forge HTML URL for this issue (always set)
    PlanPRURL string // plan PR HTML URL, "" if none
    PlanPRNum int    // plan PR number, 0 if none
    CodePRURL string // code PR HTML URL, "" if none
    CodePRNum int    // code PR number, 0 if none
}
```

In `readIssue`:
- `IssueURL = issueURL(cfg.RepoURL, n)`.
- Read `plan-pr-url` / `plan-pr-number` from per-issue meta and populate `PlanPRURL` / `PlanPRNum`.
- Read `code-pr-url` / `code-pr-number` (see step 4) and populate `CodePRURL` / `CodePRNum`.

### 3. Templates

`internal/webui/templates/loop.html`:
- Replace `#NNN` column with `<a href="{{.IssueURL}}" target="_blank" rel="noopener">#{{.Number}} ↗</a>` and add a separate small "details" link in the row (e.g. on the Prompt column or a new "Details" cell that points to `/loop/{{$.Loop.Name}}/issue/{{.Number}}`). Trade-off worth flagging: making the issue number jump to GitHub matches "one-click jump" but moves the path to internal detail. I'll route internal access via a separate small link in the same row.
- Add a "Links" column listing the plan-PR / code-PR badges when present:
  - `<a href="{{.PlanPRURL}}" target="_blank" rel="noopener">plan PR #{{.PlanPRNum}}</a>`
  - `<a href="{{.CodePRURL}}" target="_blank" rel="noopener">PR #{{.CodePRNum}}</a>`

`internal/webui/templates/issue.html`:
- In the header (next to `Issue #N`), add a `<a target="_blank" rel="noopener">` link to `{{.IssueURL}}` (e.g. "view on GitHub ↗").
- Add `dt`/`dd` rows for plan-PR and code-PR links when present.

The `_blank` link must always carry `rel="noopener"` (htmx already loads bootstrap; this is just an attribute).

### 4. Persist code-PR number/URL into meta

The plan PR is already in meta (`plan-pr-number` / `plan-pr-url`, `internal/loop/locks.go:62-67`). The code PR is only discovered live via `Tracker.FindPRByBranchPrefix` in `pollPRFeedbackOne` (`internal/loop/loop.go:1349`).

Add two new meta keys in `internal/loop/locks.go`:

```go
const codePRNumberKey = "code-pr-number"
const codePRURLKey    = "code-pr-url"
```

In `pollPRFeedbackOne` (`internal/loop/loop.go:1347-1354`), after `FindPRByBranchPrefix` returns a non-nil `pr`, write the keys (idempotent; only writes when changed to avoid churn on every tick). Keys are intentionally not cleaned up by `cleanup` so re-triggers find the same PR — same lifetime as the plan-PR keys.

Add a tiny reader analogous to `readPlanPR` and call it from `data.readIssue`. Both readers live in `internal/loop/plan.go` (or beside it); to avoid an import cycle from `webui` → `loop`, expose the key strings via a small exported helper or duplicate the literals in `data.go` with a short comment pointing at `locks.go` as the source of truth.

Recommendation: just hard-code `"plan-pr-url"` / `"code-pr-url"` etc. in `data.go` (one-line comment crediting `internal/loop/locks.go`). Keeps webui's "read-only filesystem viewer" boundary intact (the package comment in `data.go:1-8` is explicit about not depending on the loop runner). Yes, that's two places naming the same constant — that's the lesser evil given the package boundary.

### 5. Tests

`internal/webui/server_test.go`:
- Add `TestIssueURL` unit test for the helper (trailing slash, basic case).
- Extend `TestLoopPartial` (or add a sibling) that seeds a `NNNN.meta` directory with `plan-pr-url` / `code-pr-url` and asserts the rendered HTML contains the expected `href`s and `target="_blank"`.
- Assert the GitHub issue link is rendered for an issue even when no PRs exist.

`internal/loop/` (or wherever `pollPRFeedbackOne` is covered): a small test that calling the function with a fake tracker returning a PR persists `code-pr-number` / `code-pr-url`.

### 6. Out of scope

- No new forge calls from the webui — everything reads from disk.
- No retroactive backfill for issues whose code PR was opened before this change; the keys will appear on the next PR-feedback tick that discovers the PR.
- No styling beyond a small "↗" affordance — defer richer visuals.

## Files touched

- `internal/webui/data.go` — `issueURL` helper, extend `IssueView`, read PR meta keys.
- `internal/webui/templates/loop.html` — external link + Links column.
- `internal/webui/templates/issue.html` — external link in header + PR rows.
- `internal/webui/server_test.go` — tests for URL construction and rendering.
- `internal/loop/locks.go` — `codePRNumberKey` / `codePRURLKey` constants + doc comments matching the plan-PR style.
- `internal/loop/loop.go` (`pollPRFeedbackOne`) — persist code-PR number/URL after discovery.
- `internal/loop/plan.go` (or new `internal/loop/pr_meta.go`) — `readCodePR` mirror of `readPlanPR`; covered by a unit test.

## Open question for review

The repo URL → issue URL construction assumes GitHub-style `/issues/N`. If a non-GitHub forge is ever wired in, the helper should switch on the forge type. Acceptable for now since the tracker has only GitHub.
