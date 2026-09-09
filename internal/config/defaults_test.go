package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDefaultPromptsParse keeps the embedded defaults compatible with the
// prompt parser: every name in DefaultNames must yield a fully validated
// Prompt without falling back on an external file.
func TestDefaultPromptsParse(t *testing.T) {
	for _, name := range DefaultNames {
		p, err := LoadDefaultPrompt(name)
		if err != nil {
			t.Errorf("LoadDefaultPrompt(%q): %v", name, err)
			continue
		}
		if p.Name != name {
			t.Errorf("Name = %q, want %q", p.Name, name)
		}
		if !strings.HasPrefix(p.InputLabel, LabelNamespace) {
			t.Errorf("%s InputLabel = %q", name, p.InputLabel)
		}
		if p.Body == "" {
			t.Errorf("%s body is empty", name)
		}
	}
}

func TestLoadDefaultPromptUnknownName(t *testing.T) {
	_, err := LoadDefaultPrompt("nope-does-not-exist")
	if err == nil || !strings.Contains(err.Error(), "unknown default") {
		t.Fatalf("expected unknown-default error, got: %v", err)
	}
}

// The built-in "code" prompt declares exactly one route: "no-change", which
// lets the agent resolve an issue that needs no code change (e.g. a ci-failure
// tracker whose workflow is already green again) straight to OutputLabel
// instead of holding it in the CI gate until the no-PR watchdog escalates it
// to a supervisor (issue #995).
func TestDefaultCodePromptNoChangeRoute(t *testing.T) {
	code, err := LoadDefaultPrompt("code")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := code.Routes["no-change"], code.OutputLabel; got != want {
		t.Errorf("code routes[no-change] = %q, want %q", got, want)
	}
	if len(code.Routes) != 1 {
		t.Errorf("code routes = %#v, want only no-change", code.Routes)
	}
}

// The built-in "plan" prompt carries the questions split (issue #904) and the
// enumerate-choices guidance (issue #1008). These texts are what
// configdb.ReseedBuiltinPrompts copies into every existing repo (issue #1029),
// so a silent regression of the embedded markdown would ship a stale refresh.
func TestDefaultPlanPromptCarriesQuestionsSplit(t *testing.T) {
	plan, err := LoadDefaultPrompt("plan")
	if err != nil {
		t.Fatal(err)
	}
	if plan.QuestionsLabel != "loop/plan-questions" {
		t.Errorf("plan QuestionsLabel = %q, want loop/plan-questions", plan.QuestionsLabel)
	}
	for _, want := range []string{"loop/plan-questions", "loop/plan-done", "Option A:", "Option B:"} {
		if !strings.Contains(plan.Body, want) {
			t.Errorf("plan body is missing %q", want)
		}
	}
}

// The built-in "triage" prompt sweeps a single open issue to a terminal
// decision: two of its routes close the issue (RouteClose), one hands it to
// the planner (loop/plan) and one parks it (later). RouteClose is a reserved
// target that names no label, so it must survive parsing verbatim rather than
// being rejected as an unknown route target.
func TestDefaultTriagePromptRoutes(t *testing.T) {
	triage, err := LoadDefaultPrompt("triage")
	if err != nil {
		t.Fatal(err)
	}
	if triage.InputLabel != "loop/triage" {
		t.Errorf("triage InputLabel = %q, want loop/triage", triage.InputLabel)
	}
	want := map[string]string{
		"close-done":      RouteClose,
		"close-duplicate": RouteClose,
		"queue":           "loop/plan",
		"backlog":         "later",
	}
	for token, target := range want {
		if got := triage.Routes[token]; got != target {
			t.Errorf("triage routes[%q] = %q, want %q", token, got, target)
		}
	}
	if len(triage.Routes) != len(want) {
		t.Errorf("triage routes = %#v, want exactly %#v", triage.Routes, want)
	}
	// The prompt must forbid unexplained closes; the "close without evidence"
	// guidance is the load-bearing instruction, so guard it against silent
	// removal the way the plan-prompt test guards its questions split.
	for _, phrase := range []string{"Never close without evidence", "loop-route: close-done", "loop-route: queue"} {
		if !strings.Contains(triage.Body, phrase) {
			t.Errorf("triage body is missing %q", phrase)
		}
	}
}

// The built-in "code" prompt gates on CI: a successful run is held in
// loop/code-ci-pending until the PR's CI passes before advancing to
// loop/code-done, rather than marking the issue done the moment the agent
// exits (issue #111).
func TestDefaultCodePromptGatesOnCI(t *testing.T) {
	code, err := LoadDefaultPrompt("code")
	if err != nil {
		t.Fatal(err)
	}
	if code.CIGateLabel != "loop/code-ci-pending" {
		t.Errorf("code CIGateLabel = %q, want loop/code-ci-pending", code.CIGateLabel)
	}
	if code.MaxCIFixes < 1 {
		t.Errorf("code MaxCIFixes = %d, want >= 1 so CI failures are retried", code.MaxCIFixes)
	}
	if code.CIPendingTimeout != DefaultCIPendingTimeout {
		t.Errorf("code CIPendingTimeout = %s, want %s so a stuck CI workflow eventually escalates",
			code.CIPendingTimeout, DefaultCIPendingTimeout)
	}
	if code.PendingInfraTimeout != DefaultPendingInfraTimeout {
		t.Errorf("code PendingInfraTimeout = %s, want %s so a worker Pod wedged before the agent starts fails fast",
			code.PendingInfraTimeout, DefaultPendingInfraTimeout)
	}
}

// The built-in "code" prompt opts in to the auto-merge flow so an issue
// carrying the `automerge` label is merged automatically once CI is green
// (issue #428). Without this, pollAutoMerge is skipped entirely and the
// label has no effect on the built-in workflow.
func TestDefaultCodePromptEnablesAutoMerge(t *testing.T) {
	code, err := LoadDefaultPrompt("code")
	if err != nil {
		t.Fatal(err)
	}
	if code.AutoMergeLabel != DefaultAutoMergeLabel {
		t.Errorf("code AutoMergeLabel = %q, want %q", code.AutoMergeLabel, DefaultAutoMergeLabel)
	}
	if code.WaitingForReviewLabel != DefaultWaitingForReviewLabel {
		t.Errorf("code WaitingForReviewLabel = %q, want %q (parser fills it when autoMergeLabel is set)",
			code.WaitingForReviewLabel, DefaultWaitingForReviewLabel)
	}
}

// The built-in "alert-report" prompt (issue #1247) is a standalone loop that
// root-causes a firing alert from a machine-generated report. Its labels drive
// the loop/alert-report -> loop/alert-report-reviewed state machine, and the
// body's load-bearing guidance is that this phase concludes only — it never
// opens a PR — so guard both against silent regression the way the plan/triage
// prompt tests do.
func TestDefaultAlertReportPrompt(t *testing.T) {
	alert, err := LoadDefaultPrompt("alert-report")
	if err != nil {
		t.Fatal(err)
	}
	if alert.InputLabel != "loop/alert-report" {
		t.Errorf("alert-report InputLabel = %q, want loop/alert-report", alert.InputLabel)
	}
	if alert.InProcessLabel != "loop/alert-report-in-process" {
		t.Errorf("alert-report InProcessLabel = %q, want loop/alert-report-in-process", alert.InProcessLabel)
	}
	if alert.OutputLabel != "loop/alert-report-reviewed" {
		t.Errorf("alert-report OutputLabel = %q, want loop/alert-report-reviewed", alert.OutputLabel)
	}
	if alert.Concurrency != 1 {
		t.Errorf("alert-report Concurrency = %d, want 1", alert.Concurrency)
	}
	for _, phrase := range []string{"root-cause", "conclusion", "Do **not**", "loop/code"} {
		if !strings.Contains(alert.Body, phrase) {
			t.Errorf("alert-report body is missing %q", phrase)
		}
	}
}

// The built-in "sre" prompt (issue #1166) is the OpenSRE-style loop that
// root-causes a firing alert and either opens a PR with a fix or posts an
// evidence-linked conclusion. Unlike alert-report it is PR-capable, so it gates
// on CI like the code prompt and carries a `no-fix` route to its OutputLabel for
// the analysis-only path (mirroring code's `no-change` route). Guard the labels,
// the CI gate, the route and the load-bearing body guidance against silent
// regression the way the other prompt tests do.
func TestDefaultSREPrompt(t *testing.T) {
	sre, err := LoadDefaultPrompt("sre")
	if err != nil {
		t.Fatal(err)
	}
	if sre.InputLabel != "loop/sre" {
		t.Errorf("sre InputLabel = %q, want loop/sre", sre.InputLabel)
	}
	if sre.InProcessLabel != "loop/sre-in-process" {
		t.Errorf("sre InProcessLabel = %q, want loop/sre-in-process", sre.InProcessLabel)
	}
	if sre.OutputLabel != "loop/sre-reviewed" {
		t.Errorf("sre OutputLabel = %q, want loop/sre-reviewed", sre.OutputLabel)
	}
	if sre.CIGateLabel != "loop/sre-ci-pending" {
		t.Errorf("sre CIGateLabel = %q, want loop/sre-ci-pending", sre.CIGateLabel)
	}
	if sre.Concurrency != 1 {
		t.Errorf("sre Concurrency = %d, want 1", sre.Concurrency)
	}
	if got, want := sre.Routes["no-fix"], sre.OutputLabel; got != want {
		t.Errorf("sre routes[no-fix] = %q, want %q", got, want)
	}
	if sre.AutoMergeLabel != DefaultAutoMergeLabel {
		t.Errorf("sre AutoMergeLabel = %q, want %q", sre.AutoMergeLabel, DefaultAutoMergeLabel)
	}
	for _, phrase := range []string{"root-cause", "pull request", "loop-route: no-fix", "GitOps", "git clone"} {
		if !strings.Contains(sre.Body, phrase) {
			t.Errorf("sre body is missing %q", phrase)
		}
	}
}

// The built-in "retro" prompt (issue #772) is a standalone loop that mines
// recent acpx run history for harness gaps. Its labels drive the loop/retro ->
// loop/retro-done state machine, and reportIssue: true routes its final message
// into a fresh loop/plan issue rather than a comment on the trigger. The
// load-bearing guidance — that it is read-only and hunts harness (not task)
// failures — is guarded against silent regression the way the other prompt
// tests are.
func TestDefaultRetroPrompt(t *testing.T) {
	retro, err := LoadDefaultPrompt("retro")
	if err != nil {
		t.Fatal(err)
	}
	if retro.InputLabel != "loop/retro" {
		t.Errorf("retro InputLabel = %q, want loop/retro", retro.InputLabel)
	}
	if retro.InProcessLabel != "loop/retro-in-process" {
		t.Errorf("retro InProcessLabel = %q, want loop/retro-in-process", retro.InProcessLabel)
	}
	if retro.OutputLabel != "loop/retro-done" {
		t.Errorf("retro OutputLabel = %q, want loop/retro-done", retro.OutputLabel)
	}
	if retro.Concurrency != 1 {
		t.Errorf("retro Concurrency = %d, want 1", retro.Concurrency)
	}
	if !retro.ReportIssue {
		t.Error("retro ReportIssue = false, want true so its findings are filed as a fresh issue")
	}
	for _, phrase := range []string{"harness gap", "read-only", "command not found", "loop/plan"} {
		if !strings.Contains(retro.Body, phrase) {
			t.Errorf("retro body is missing %q", phrase)
		}
	}
}

// A user file with `default: plan` adopts the built-in's body, concurrency,
// timeout and routes while keeping whatever the user explicitly set in
// front-matter (here: an override of the InputLabel).
func TestLoadPromptDefaultDirectivePullsBody(t *testing.T) {
	path := writeUserPrompt(t, "myplan.md", `---
inputLabel: loop/myplan
inProcessLabel: loop/myplan-in-process
outputLabel: loop/myplan-done
default: plan
---
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	builtin, err := LoadDefaultPrompt("plan")
	if err != nil {
		t.Fatal(err)
	}
	if p.Body != builtin.Body {
		t.Errorf("body not adopted from default plan")
	}
	if p.Concurrency != builtin.Concurrency {
		t.Errorf("Concurrency = %d, want %d (from default)", p.Concurrency, builtin.Concurrency)
	}
	if p.InputLabel != "loop/myplan" {
		t.Errorf("user-set InputLabel not preserved: %q", p.InputLabel)
	}
}

func TestLoadPromptDefaultDirectiveBodyConflict(t *testing.T) {
	path := writeUserPrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
default: plan
---
extra body that conflicts
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "cannot combine a body with default") {
		t.Fatalf("expected body+default conflict, got: %v", err)
	}
}

func TestLoadPromptDefaultDirectiveUnknownName(t *testing.T) {
	path := writeUserPrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
default: not-a-builtin
---
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "unknown default") {
		t.Fatalf("expected unknown-default error, got: %v", err)
	}
}

// writeUserPrompt is a small helper for tests in this file: writes a prompt
// file to a temp dir and returns its absolute path.
func writeUserPrompt(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
